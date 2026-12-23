#requires -version 5.1
<#
Bez Hands Windows installer.

Default (no -HubUrl): installs one Bez Hands Full with an embedded executor.
Use -Role full for a full local installation. Use -Role client -HubUrl URL
to run only ShellMCP against an existing Hub. Providing a remote -HubUrl
continues to select executor mode. Repeat installs retain the existing role,
device identity, and Hub credentials.

Remote agent mode (explicit non-loopback -HubUrl): installs only the
ShellMCP agent against an existing Hub. The agent generates its own
credential, registers with that Hub, and waits in the Hub pending list
until that Hub's admin approves server "shell:<COMPUTERNAME>".

No git checkout, no private repo, no local Go or Python runtime.
Autostart uses built-in Windows Task Scheduler.

For a fresh side-by-side remote agent, pass -Isolated -System with explicit
-InstallDir, -HubUrl, -TaskName, -ShellmcpPort, -ShellmcpName and -PackageUrl.
It generates separate credentials and state, refuses existing targets, and
supports -NoStart. Self-repair is disabled by default in isolated mode. Enable
it only after verifying the installed candidate is build 1156 or newer, with
the task-isolated Windows updater; older public packages may target Blue.
-LatestBuild caps the normal GitHub update channel without skipping a published
release; -DisableSelfRepair stages the installation with self-repair disabled.

Usage:
  iwr -UseBasicParsing https://became.bezrabotnyi.com/install_win.ps1 | iex
  powershell -ExecutionPolicy Bypass -File .\install_win.ps1 -HubUrl https://became.bezrabotnyi.com -ShellmcpToken srv_secret

Env overrides:
  PACKAGE_URL, GPTADMIN_DIR, HUB_URL, SHELLMCP_TOKEN, CTL_TOKEN,
  ADMIN_PASSWORD, OAUTH_CLIENT_SECRET, GPTADMIN_HUB_PORT, SHELLMCP_PORT,
  SHELLMCP_BIND, SHELLMCP_NAME, SHELLMCP_URL, SHELLMCP_TRANSPORT,
  HUB_PUBLIC_KEY, SHELLMCP_TASK_NAME
#>

param(
    [ValidateSet('', 'full', 'client', 'node', 'executor')]
    [string]$Role = $env:GPTADMIN_INSTALL_ROLE,
    [string]$PackageUrl = $env:PACKAGE_URL,
    [string]$InstallDir = $env:GPTADMIN_DIR,
    [string]$HubUrl = $env:HUB_URL,
    [string]$ShellmcpToken = $env:SHELLMCP_TOKEN,
    [string]$CtlToken = $env:CTL_TOKEN,
    [string]$AdminPassword = $env:ADMIN_PASSWORD,
    [string]$OAuthClientSecret = $env:OAUTH_CLIENT_SECRET,
    [int]$HubPort = $(if ($env:GPTADMIN_HUB_PORT) { [int]$env:GPTADMIN_HUB_PORT } else { 9001 }),
    [int]$ShellmcpPort = $(if ($env:SHELLMCP_PORT) { [int]$env:SHELLMCP_PORT } else { 25900 }),
    [string]$ShellmcpBind = $(if ($env:SHELLMCP_BIND) { $env:SHELLMCP_BIND } else { '0.0.0.0' }),
    [string]$ShellmcpName = $env:SHELLMCP_NAME,
    [string]$ShellmcpUrl = $env:SHELLMCP_URL,
    [string]$ShellmcpTransport = $(if ($env:SHELLMCP_TRANSPORT) { $env:SHELLMCP_TRANSPORT } else { 'polling' }),
    [string]$HubPublicKey = $(if ($env:HUB_PUBLIC_KEY) { $env:HUB_PUBLIC_KEY } else { 'mEhYDiOc9ZxY54dXelDTsVD2Wjew3f6R0f2dVW2qKPQ' }),
    [string]$TaskName = $env:SHELLMCP_TASK_NAME,
    [switch]$User,
    [switch]$System,
    [switch]$Uninstall,
    [switch]$NoStart,
    [switch]$NoBrowserUse,
    [switch]$NoComputerUse,
    [switch]$NoSecrets,
    [switch]$Isolated,
    [ValidateRange(0, 2147483647)]
    [int]$LatestBuild = 0,
    [switch]$DisableSelfRepair
)

$ErrorActionPreference = 'Stop'
if ($Role -eq 'full') { $Role = 'node' }
if ($Role -eq 'client') { $Role = 'executor' }
$InstallerArguments = $PSBoundParameters

function Test-Admin {
    $id = [Security.Principal.WindowsIdentity]::GetCurrent()
    $principal = New-Object Security.Principal.WindowsPrincipal($id)
    return $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Test-SystemPrincipal {
    try { return [Security.Principal.WindowsIdentity]::GetCurrent().User.Value -eq 'S-1-5-18' }
    catch { return $false }
}

function New-RandomToken {
    $bytes = New-Object byte[] 32
    [Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
    return [Convert]::ToBase64String($bytes).TrimEnd('=').Replace('+', '-').Replace('/', '_')
}

function Test-LoopbackUrl {
    param([string]$Url)
    try { $uri = [Uri]$Url } catch { return $false }
    if ($uri.Scheme -notin @('http', 'https')) { return $false }
    return @('127.0.0.1', 'localhost', '::1').Contains($uri.Host)
}

function Get-OwnedProcess {
    param([string]$Name, [string]$Path)
    return @(Get-Process -Name $Name -ErrorAction SilentlyContinue | Where-Object {
        try { $_.Path -and ([System.IO.Path]::GetFullPath($_.Path) -eq [System.IO.Path]::GetFullPath($Path)) } catch { $false }
    })
}

function Stop-OwnedRuntime([string]$Name, [string]$Path) {
    foreach ($owned in @(Get-OwnedProcess -Name $Name -Path $Path)) {
        $owned.Kill()
        if (-not $owned.WaitForExit(10000)) { throw "$Name did not stop at $Path." }
        $owned.Dispose()
    }
}

$IsAdmin = Test-Admin
$IsSystemPrincipal = Test-SystemPrincipal
$UserMode = $User -or ((-not $System) -and (-not $IsAdmin))

# Isolated is an initial side-by-side installation, never an upgrade/uninstall.
# Check supplied arguments before creating files, changing tasks or downloading.
if ($Isolated) {
    if (-not $System -or $User -or $Uninstall) {
        throw 'Isolated install requires -System and cannot use -User or -Uninstall.'
    }
    foreach ($required in @('InstallDir', 'HubUrl', 'TaskName', 'ShellmcpPort', 'ShellmcpName', 'PackageUrl')) {
        if (-not $InstallerArguments.ContainsKey($required)) {
            throw "Isolated install requires an explicit -$required."
        }
    }
    if ([string]::IsNullOrWhiteSpace($PackageUrl)) {
        throw 'Isolated install requires a nonempty -PackageUrl.'
    }
    if (-not $InstallerArguments.ContainsKey('DisableSelfRepair')) { $DisableSelfRepair = $true }
    if ($InstallerArguments.ContainsKey('ShellmcpToken')) {
        throw 'Isolated install generates a new local credential; do not supply -ShellmcpToken.'
    }
    try { $isolatedHub = [Uri]$HubUrl } catch { throw 'Isolated install requires an absolute remote Hub URL.' }
    if (-not $isolatedHub.IsAbsoluteUri -or $isolatedHub.Scheme -notin @('http', 'https') -or $isolatedHub.IsLoopback) {
        throw 'Isolated install requires an absolute remote Hub URL.'
    }
    if (-not $InstallDir -or -not [IO.Path]::IsPathRooted($InstallDir)) {
        throw 'Isolated install requires an absolute installation directory.'
    }
    $InstallDir = [IO.Path]::GetFullPath($InstallDir).TrimEnd('\')
    $reservedDirs = @((Join-Path $env:ProgramData 'gptadmin'), (Join-Path $env:LOCALAPPDATA 'gptadmin'))
    if ($env:GPTADMIN_DIR) { $reservedDirs += $env:GPTADMIN_DIR }
    foreach ($reserved in $reservedDirs) {
        $reservedPath = [IO.Path]::GetFullPath($reserved).TrimEnd('\')
        if ($InstallDir.Equals($reservedPath, [StringComparison]::OrdinalIgnoreCase) -or
            $InstallDir.StartsWith($reservedPath + '\', [StringComparison]::OrdinalIgnoreCase) -or
            $reservedPath.StartsWith($InstallDir + '\', [StringComparison]::OrdinalIgnoreCase)) {
            throw 'Isolated install directory must be separate from the existing/default installation.'
        }
    }
    if (-not $TaskName -or $TaskName.Length -gt 180 -or $TaskName -match '[\\/:*?"<>|\x00-\x1f]' -or
        $TaskName -in @('.', '..') -or $TaskName -eq 'gptadmin-shellmcp' -or $TaskName -eq $env:SHELLMCP_SERVICE_NAME -or $TaskName -eq $env:SHELLMCP_TASK_NAME) {
        throw 'Isolated install requires a distinct non-default task name.'
    }
    if ($ShellmcpPort -lt 1 -or $ShellmcpPort -gt 65535 -or $ShellmcpPort -eq 25900) {
        throw 'Isolated install requires a distinct non-default port in 1..65535.'
    }
    foreach ($oldPort in @($env:SHELL_PORT, $env:SHELLMCP_PORT)) {
        if ($oldPort -and [string]$ShellmcpPort -eq [string]$oldPort) {
            throw 'Isolated install port matches the inherited agent port.'
        }
    }
    if (-not $ShellmcpName -or $ShellmcpName -eq $env:COMPUTERNAME -or
        $ShellmcpName -eq $env:SHELL_NAME -or $ShellmcpName -eq $env:SHELLMCP_NAME) {
        throw 'Isolated install requires a distinct agent name.'
    }
    $HubUrl = $HubUrl.TrimEnd('/')
    $ShellmcpToken = ''
    if (-not $InstallerArguments.ContainsKey('ShellmcpBind')) { $ShellmcpBind = '127.0.0.1' }
    if (-not $InstallerArguments.ContainsKey('ShellmcpTransport')) { $ShellmcpTransport = 'polling' }
    if (-not $InstallerArguments.ContainsKey('ShellmcpUrl')) { $ShellmcpUrl = "http://$env:COMPUTERNAME" + ':' + $ShellmcpPort }
    if (-not $InstallerArguments.ContainsKey('HubPublicKey')) { $HubPublicKey = 'mEhYDiOc9ZxY54dXelDTsVD2Wjew3f6R0f2dVW2qKPQ' }
}

if (-not $InstallDir) {
    if ($UserMode) { $InstallDir = Join-Path $env:LOCALAPPDATA 'gptadmin' }
    else { $InstallDir = Join-Path $env:ProgramData 'gptadmin' }
}

function Read-InstallEnv {
    param([string]$Path)
    $values = @{}
    if (Test-Path -LiteralPath $Path -PathType Leaf) {
        foreach ($line in Get-Content -LiteralPath $Path) {
            $kv = $line -split '=', 2
            if ($kv.Length -eq 2) { $values[$kv[0]] = $kv[1] }
        }
    }
    return $values
}

$readerPending = Join-Path $InstallDir 'config\reader.pending'
$readerConfirmed = Join-Path $InstallDir 'config\reader.confirmed'
$readerBackup = Join-Path $InstallDir 'config\reader.previous.env'
if ((Test-Path -LiteralPath $readerPending) -and -not (Test-Path -LiteralPath $readerConfirmed) -and (Test-Path -LiteralPath $readerBackup)) {
    Copy-Item -LiteralPath $readerBackup -Destination (Join-Path $InstallDir 'node.env') -Force
}
$previousNode = Read-InstallEnv (Join-Path $InstallDir 'node.env')
$previousHub = Read-InstallEnv (Join-Path $InstallDir 'hub.env')
$previousAgent = Read-InstallEnv (Join-Path $InstallDir 'shellmcp.env')
$installedRole = if ($previousNode.Count -or $previousHub.Count) { 'node' }
                 elseif ($previousAgent.Count) { 'executor' }
if ($Isolated -and $installedRole) { throw 'Isolated install refuses an existing runtime configuration.' }
if (-not $Role) {
    if ($HubUrl) { $Role = if (Test-LoopbackUrl $HubUrl) { 'node' } else { 'executor' } }
    elseif ($installedRole) { $Role = $installedRole }
    else { $Role = 'node' }
}
$LocalHub = $Role -eq 'node'
if ($installedRole -and $Role -ne $installedRole -and -not $Uninstall) {
    throw "Installation directory already holds role '$installedRole'. Use a separate directory for role '$Role'."
}
if ($Isolated -and $LocalHub) { throw 'The -Isolated option installs an executor.' }
if ($LocalHub) {
    if ($HubUrl -and -not (Test-LoopbackUrl $HubUrl)) { throw 'Full starts its own Server. Use -Role client to connect to a remote Hub.' }
    $saved = if ($previousNode.Count) { $previousNode } else { @{} + $previousAgent }
    if (-not $previousNode.Count) { foreach ($key in $previousHub.Keys) { $saved[$key] = $previousHub[$key] } }
    if (-not $InstallerArguments.ContainsKey('HubPort') -and -not $env:GPTADMIN_HUB_PORT -and $saved.GPTADMIN_HUB_PORT) { $HubPort = [int]$saved.GPTADMIN_HUB_PORT }
    $HubUrl = "http://127.0.0.1:$HubPort"
    if (-not $CtlToken) { $CtlToken = $saved.CTL_TOKEN }
    if (-not $AdminPassword) { $AdminPassword = $saved.ADMIN_PASSWORD }
    if (-not $OAuthClientSecret) { $OAuthClientSecret = $saved.OAUTH_CLIENT_SECRET }
} else {
    $saved = $previousAgent
    if (-not $HubUrl) { $HubUrl = $saved.HUB_URL }
    if (-not $HubUrl -and -not $Uninstall) { throw 'An executor needs -HubUrl pointing to its managing Hub.' }
}
if (-not $ShellmcpToken) { $ShellmcpToken = $saved.SHELLMCP_TOKEN }
if (-not $InstallerArguments.ContainsKey('ShellmcpPort') -and -not $env:SHELLMCP_PORT -and $saved.SHELLMCP_PORT) { $ShellmcpPort = [int]$saved.SHELLMCP_PORT }
if (-not $InstallerArguments.ContainsKey('ShellmcpTransport') -and -not $env:SHELLMCP_TRANSPORT -and $saved.SHELLMCP_TRANSPORT) { $ShellmcpTransport = $saved.SHELLMCP_TRANSPORT }
if (-not $InstallerArguments.ContainsKey('ShellmcpBind') -and -not $env:SHELLMCP_BIND -and $saved.SHELLMCP_HOST) { $ShellmcpBind = $saved.SHELLMCP_HOST }
if (-not $ShellmcpUrl) { $ShellmcpUrl = $saved.SHELLMCP_URL }
if (-not $ShellmcpName) { $ShellmcpName = $saved.SHELLMCP_NAME }
if (-not $ShellmcpName) { $ShellmcpName = $previousAgent.SHELLMCP_NAME }
if (-not $TaskName -and ($previousNode.Count -or -not $LocalHub)) { $TaskName = $saved.SHELLMCP_SERVICE_NAME }

$TokenProvided = [bool]$ShellmcpToken
if (-not $ShellmcpToken) { $ShellmcpToken = New-RandomToken }
if ($TokenProvided -and ($ShellmcpToken.Length -lt 16 -or $ShellmcpToken.Length -gt 4096 -or $ShellmcpToken -match '\s|[<>]')) {
    throw 'SHELLMCP_TOKEN must be one non-whitespace line; refusing malformed credential material.'
}
if ($LocalHub) {
    if (-not $CtlToken) { $CtlToken = New-RandomToken }
    if (-not $AdminPassword) { $AdminPassword = New-RandomToken }
    if (-not $OAuthClientSecret) { $OAuthClientSecret = New-RandomToken }
}
if (-not $ShellmcpName) { $ShellmcpName = $env:COMPUTERNAME }
if (-not $ShellmcpUrl) { $ShellmcpUrl = "http://$ShellmcpName`:$ShellmcpPort" }
$runtimeName = if ($LocalHub) { 'gptadmin-node' } else { 'shellmcp' }
if (-not $TaskName) {
    $TaskName = if ($LocalHub) { 'gptadmin-node' } else { 'gptadmin-shellmcp' }
    if ($UserMode) { $TaskName += "-$env:USERNAME" }
}

if ($TaskName -match '[\\/:*?"<>|\x00-\x1f]' -or $TaskName -in @('.', '..')) { throw 'Invalid Windows task name.' }
$InstallDir = [System.IO.Path]::GetFullPath($InstallDir)
$BinDir = Join-Path $InstallDir 'bin'
$LogDir = Join-Path $InstallDir 'logs'
$IdentityDir = Join-Path $InstallDir 'identity'
$SpoolDir = Join-Path $InstallDir 'spool'
$OutboxDir = Join-Path $SpoolDir 'outbox'
$ConfigDir = Join-Path $InstallDir 'config'
$McpConfigFile = Join-Path $ConfigDir 'mcp.json'
$PublicDir = Join-Path $InstallDir 'public'
$runtimeBase = if ($LocalHub) { 'node' } else { 'shellmcp' }
$EnvFile = Join-Path $InstallDir "$runtimeBase.env"
$RunScript = Join-Path $InstallDir "run_$runtimeBase.ps1"
$BatchScript = Join-Path $InstallDir "run_$runtimeBase.cmd"
$CredentialsFile = Join-Path $InstallDir 'ADMIN-CREDENTIALS.txt'
$HubPublicKeyFile = Join-Path $InstallDir 'hub_ed25519.pub'
$CurrentExe = Join-Path $BinDir "$runtimeName.exe"
$StartupDir = if ($UserMode -or $env:APPDATA) { Join-Path $env:APPDATA 'Microsoft\Windows\Start Menu\Programs\Startup' } else { $InstallDir }
$startupName = if ($LocalHub) { 'gptadmin-node' } else { 'gptadmin-shellmcp' }
if ($TaskName -ne "$startupName-$env:USERNAME" -and $TaskName -ne $startupName) { $startupName = $TaskName }
$StartupScript = Join-Path $StartupDir "$startupName.cmd"

function Require-Admin {
    if (-not $IsAdmin -and -not $IsSystemPrincipal) {
        throw 'Run PowerShell as Administrator, or use -User for per-user install.'
    }
}

function Assert-IsolatedTarget {
    if (-not $Isolated) { return }
    if (Test-Path -LiteralPath $BinDir) {
        throw 'Isolated install refuses an existing bin directory.'
    }
    if (Test-Path -LiteralPath $CurrentExe) {
        throw 'Isolated install refuses an existing executable.'
    }
    $existingTask = @(Get-ScheduledTask -TaskPath '\' -ErrorAction Stop | Where-Object { $_.TaskName -eq $TaskName })
    if ($existingTask.Count -gt 0) {
        throw 'Isolated install refuses an existing scheduled task.'
    }
}

function Get-WindowsPackageArch {
    # PROCESSOR_ARCHITEW6432 identifies the native OS when PowerShell runs under WOW64.
    $arch = $env:PROCESSOR_ARCHITEW6432
    if (-not $arch) {
        try { $arch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString() }
        catch { $arch = $env:PROCESSOR_ARCHITECTURE }
    }
    switch ($arch) {
        'X64' { return 'x64' }
        'AMD64' { return 'x64' }
        'ARM64' { return 'arm64' }
        default { throw "Unsupported Windows OS architecture '$arch'." }
    }
}

function Get-WindowsReleaseText([string]$Uri) {
    $headers = @{ 'User-Agent' = 'GPTAdmin-Windows-Installer' }
    $response = Invoke-WebRequest -UseBasicParsing -Uri $Uri -Headers $headers -TimeoutSec 30
    if ($response.Content -is [byte[]]) { return [Text.Encoding]::UTF8.GetString($response.Content) }
    return [string]$response.Content
}

function Get-FullReleaseFiles {
    'bezhands-release-matrix.json', 'bezhands-checksums.txt', 'bezhands-desktop-installers.json', 'bezhands-setup.exe', 'bezhands-setup.exe.sha256', 'bezhands-setup.exe.build.json'
    foreach ($platform in 'windows','ubuntu','macos','android') {
        $ext = if ($platform -eq 'windows') { 'zip' } else { 'tar.gz' }
        foreach ($cpu in 'x64','arm64') {
            foreach ($kind in 'full','client') { "bezhands-$platform-$cpu-$kind.$ext" }
        }
    }
    foreach ($platform in 'linux','darwin') {
        foreach ($cpu in 'amd64','arm64') {
            "bezhands-full-$platform-$cpu.tar.gz"
            "bezhands-full-$platform-$cpu.tar.gz.sha256"
        }
    }
}

function Get-WindowsReleaseCandidates {
    $repo = 'megamen32/gptadmin_opensource'
    $candidates = @()
    $required = @(Get-FullReleaseFiles)
    try {
        for ($page = 1; ; $page++) {
            $api = "https://api.github.com/repos/$repo/releases?per_page=100&page=$page"
            $items = @(ConvertFrom-Json -InputObject (Get-WindowsReleaseText $api))
            if ($items.Count -eq 1 -and $items[0] -is [array]) { $items = $items[0] }
            foreach ($release in $items) {
                if ($release.draft -eq $false -and $release.prerelease -eq $false -and
                    $release.name -ceq "Bez Hands $($release.tag_name)" -and
                    $release.tag_name -cmatch '^v([1-9][0-9]*)$') {
                    $number = [long]$Matches[1]
                    $names = @($release.assets | Where-Object { $_.state -ceq 'uploaded' -and $_.size -gt 0 } | ForEach-Object { $_.name })
                    if (!@($required | Where-Object { $_ -cnotin $names }).Count) {
                        $candidates += [pscustomobject]@{ Tag=$release.tag_name; Version=$number; FromFeed=$false }
                    }
                }
            }
            if ($items.Count -lt 100) { break }
        }
    } catch {
        # The anonymous API has a low rate limit. The public release feed uses
        # github.com without an API token. Trust only exact official release links.
        $candidates = @()
        $raw = Get-WindowsReleaseText "https://github.com/$repo/releases.atom"
        $feed = New-Object System.Xml.XmlDocument
        $feed.XmlResolver = $null
        $feed.LoadXml($raw)
        $namespaces = New-Object System.Xml.XmlNamespaceManager($feed.NameTable)
        $namespaces.AddNamespace('a','http://www.w3.org/2005/Atom')
        $pattern = '^tag:github\.com,[0-9]+:Repository/[0-9]+/(v([1-9][0-9]*))$'
        foreach ($entry in $feed.SelectNodes('/a:feed/a:entry', $namespaces)) {
            if ($entry.SelectSingleNode('a:id', $namespaces).InnerText -cmatch $pattern -and
                $entry.SelectSingleNode('a:title', $namespaces).InnerText -ceq "Bez Hands $($Matches[1])") {
                $candidates += [pscustomobject]@{ Tag=$Matches[1]; Version=[long]$Matches[2]; FromFeed=$true }
            }
        }
    }
    return @($candidates | Sort-Object -Property Version -Descending -Unique)
}

function Resolve-WindowsReleasePackage([string]$Edition, [string]$Arch) {
    $origin = 'https://github.com/megamen32/gptadmin_opensource/releases'
    $name = "bezhands-windows-$Arch-$Edition.zip"
    $offlinePins = '{}'
    if ($PSScriptRoot -and (Test-Path -LiteralPath (Join-Path $PSScriptRoot 'offline') -PathType Leaf)) {
        $pin = (ConvertFrom-Json -InputObject $offlinePins).$name
        if (!$pin) { throw "No embedded release digest for $name." }
        return [pscustomobject]@{ Url=(Join-Path $PSScriptRoot $name); Tag=$pin.Tag; Size=$pin.Size; Sha256=$pin.Sha256; Offline=$true }
    }
    foreach ($release in @(Get-WindowsReleaseCandidates)) {
        $download = "$origin/download/$($release.Tag)"
        if ($release.FromFeed) {
            # Drafts are private. Numeric prereleases can appear in the public feed.
            $page = Get-WindowsReleaseText "$origin/tag/$($release.Tag)"
            if (!$page.Contains('/releases/expanded_assets/' + $release.Tag + '"') -or $page -match '>\s*Pre-?release\s*<') { continue }
            $assets = Get-WindowsReleaseText "$origin/expanded_assets/$($release.Tag)"
            if (@(Get-FullReleaseFiles | Where-Object { !$assets.Contains('/releases/download/' + $release.Tag + '/' + $_ + '"') }).Count) { continue }
        }
        try {
            $matrix = ConvertFrom-Json -InputObject (Get-WindowsReleaseText "$download/bezhands-release-matrix.json")
        } catch {
            if ($release.FromFeed -and [int]$_.Exception.Response.StatusCode -eq 404) { continue }
            throw
        }
        $packages = @($matrix.artifacts) + @($matrix.node_artifacts)
        $expected = @(Get-FullReleaseFiles | Where-Object { $_ -cmatch '\.(zip|tar\.gz)$' })
        if ($matrix.schema -cne 'gptadmin.release-matrix/v2' -or [string]$matrix.build_version -cne [string]$release.Version -or
            $matrix.git_commit -cnotmatch '^[0-9a-f]{40}$' -or $matrix.artifacts.Count -ne 16 -or $matrix.node_artifacts.Count -ne 4 -or
            @($expected | Where-Object { $_ -clike 'bezhands-full-*' -and $_ -cnotin $matrix.node_artifacts.file }).Count -or
            @($expected | Where-Object { $_ -cnotlike 'bezhands-full-*' -and $_ -cnotin $matrix.artifacts.file }).Count -or
            @($packages | Where-Object { $_.sha256 -cnotmatch '^[0-9a-f]{64}$' }).Count) {
            throw "Release matrix does not match $($release.Tag)."
        }
        $entries = @($matrix.artifacts | Where-Object {
            $_.platform -ceq 'windows' -and $_.arch -ceq $Arch -and $_.edition -ceq $Edition
        })
        if ($entries.Count -ne 1 -or $entries[0].file -cne $name -or [string]$entries[0].sha256 -cnotmatch '^[0-9a-f]{64}$' -or [long]$entries[0].size -le 0) {
            throw "Release $($release.Tag) must contain one verified $name."
        }
        return [pscustomobject]@{ Url="$download/$name"; Tag=$release.Tag; Size=[long]$entries[0].size; Sha256=$entries[0].sha256 }
    }
    throw 'No stable numeric Bez Hands release with a release matrix is available.'
}

function Assert-WindowsPackage([string]$Path, $Expected) {
    if ((Get-Item -LiteralPath $Path).Length -ne $Expected.Size -or
        (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash -ne $Expected.Sha256) {
        throw "Windows package size or SHA-256 differs from release $($Expected.Tag)."
    }
}

function Add-BezHookPath([string]$PathValue, [string]$Bin) {
    foreach ($part in ($PathValue -split ';')) {
        if ($part.TrimEnd('\') -ieq $Bin.TrimEnd('\')) { return $PathValue }
    }
    if (-not $PathValue) { return $Bin }
    return "$PathValue;$Bin"
}

function Install-PackagedBezHook([string]$PackageRoot, [string]$Bin) {
    $source = Join-Path $PackageRoot 'bin/bezhook.exe'
    if (-not (Test-Path -LiteralPath $source -PathType Leaf)) { return $false }
    $target = Join-Path $Bin 'bezhook.exe'
    $marker = Join-Path $Bin '.bezhook.sha256'
    if (Test-Path -LiteralPath $target) {
        if (-not (Test-Path -LiteralPath $marker -PathType Leaf) -or
            (Get-Content -LiteralPath $marker -Raw).Trim() -ne (Get-FileHash -LiteralPath $target -Algorithm SHA256).Hash) {
            throw "Not replacing an unowned BezHook executable: $target"
        }
    }
    Copy-Item -LiteralPath $source -Destination $target -Force
    Set-Content -LiteralPath $marker -Value (Get-FileHash -LiteralPath $target -Algorithm SHA256).Hash -Encoding ASCII
    return $true
}

function Download-And-InstallArtifact {
    $expectedPackage = $null
    if (-not $PackageUrl) {
        $edition = if ($LocalHub) { 'full' } else { 'client' }
        $expectedPackage = Resolve-WindowsReleasePackage $edition (Get-WindowsPackageArch)
        $PackageUrl = $expectedPackage.Url
    }
    $tmp = Join-Path ([System.IO.Path]::GetTempPath()) ('gptadmin-win-' + [System.Guid]::NewGuid().ToString('n'))
    New-Item -ItemType Directory -Force -Path $tmp | Out-Null
    $archive = Join-Path $tmp 'gptadmin-win.zip'

    try {
        if (Test-Path -LiteralPath $PackageUrl -ErrorAction SilentlyContinue) {
            Write-Host "Installing local package $PackageUrl"
            Copy-Item -LiteralPath $PackageUrl -Destination $archive -Force
        } else {
            Write-Host "Downloading $PackageUrl"
            Invoke-WebRequest -UseBasicParsing -Uri $PackageUrl -OutFile $archive
        }
        if ($expectedPackage) { Assert-WindowsPackage $archive $expectedPackage }
        Expand-Archive -LiteralPath $archive -DestinationPath $tmp -Force

        $names = if ($LocalHub) { @('gptadmin-node.exe') } else { @('shellmcp.exe', 'shellmcp_win.exe') }
        $exe = Get-ChildItem -LiteralPath $tmp -Recurse -File | Where-Object { $_.Name -in $names } | Select-Object -First 1
        if (-not $exe) { throw "Package is missing the $runtimeName executable required by role $Role." }

        New-Item -ItemType Directory -Force -Path $InstallDir,$BinDir,$LogDir,$IdentityDir,$ConfigDir | Out-Null
        if ($UserMode) {
            # User installs must not depend on Task Scheduler access.
            Stop-OwnedRuntime -Name $runtimeName -Path $CurrentExe
        } else {
            $existing = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
            if ($existing) {
                if (-not ([string]$existing.Actions.Arguments).Contains(('"{0}"' -f $RunScript))) { throw "Task $TaskName belongs to another installation." }
                Stop-ScheduledTask -TaskName $TaskName -ErrorAction Stop
                Stop-OwnedRuntime -Name $runtimeName -Path $CurrentExe
            }
        }
        if (Test-Path -LiteralPath $CurrentExe) { Copy-Item -LiteralPath $CurrentExe -Destination "$CurrentExe.bak" -Force }
        Copy-Item -LiteralPath $exe.FullName -Destination $CurrentExe -Force
        $identitySource = Join-Path $tmp 'bin\gptadmin-reader-identity.exe'
        if ($LocalHub -and ($UserMode -or $IsSystemPrincipal) -and (-not $installedRole -or (Test-Path -LiteralPath (Join-Path $ConfigDir 'reader\reader.key'))) -and -not $saved.BEZHANDS_MANAGED_READER_IDENTITY_DIR -and -not $Isolated -and
            (-not $saved.PUBLIC_ORIGIN -or (Test-LoopbackUrl $saved.PUBLIC_ORIGIN)) -and -not $saved.MCP_RESOURCE -and -not $saved.GPTADMIN_NODE_PUBLIC_URL -and
            -not $env:PUBLIC_ORIGIN -and -not $env:MCP_RESOURCE -and -not $env:GPTADMIN_NODE_PUBLIC_URL -and
            (Test-Path -LiteralPath $identitySource -PathType Leaf)) {
            $ReaderIdentityHelper = Join-Path $BinDir 'gptadmin-reader-identity.exe'
            if (Test-Path -LiteralPath $ReaderIdentityHelper) {
                if ((Get-FileHash -LiteralPath $ReaderIdentityHelper -Algorithm SHA256).Hash -ne (Get-FileHash -LiteralPath $identitySource -Algorithm SHA256).Hash) { throw 'Reader identity helper already exists; refusing to replace it.' }
            } else { Copy-Item -LiteralPath $identitySource -Destination $ReaderIdentityHelper }
            $ReaderIdentityDir = Join-Path $ConfigDir 'reader'
            $readerLabel = & $ReaderIdentityHelper prepare $ReaderIdentityDir
            if ($LASTEXITCODE -ne 0 -or $readerLabel -cnotmatch '^u-[0-9a-f]{32}$') { throw 'Reader identity preparation failed; no public address was activated.' }
            $script:PreparedReaderLabel = $readerLabel
            $script:PreparedReaderDir = $ReaderIdentityDir
            $script:PreparedReaderHelper = $ReaderIdentityHelper
            Write-Host 'Reader identity prepared; public address is not yet activated.'
        }
        if ($LocalHub -and -not $installedRole -and -not $Isolated -and -not $env:PUBLIC_ORIGIN -and -not $env:MCP_RESOURCE -and -not $env:GPTADMIN_NODE_PUBLIC_URL) {
            if (-not $UserMode -and -not $IsSystemPrincipal) { Write-Warning 'Reader identity was not prepared for the system service; run the installer as SYSTEM to activate it.' }
            elseif (-not (Test-Path -LiteralPath $identitySource -PathType Leaf)) { Write-Warning 'This package has no Reader identity helper; no public address was activated.' }
        }
        if ($LocalHub -and (Install-PackagedBezHook $tmp $BinDir)) {
            $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
            $newPath = Add-BezHookPath $userPath $BinDir
            if ($newPath -cne $userPath) { [Environment]::SetEnvironmentVariable('Path', $newPath, 'User') }
        }
        if ($UserMode -and -not $IsAdmin -and -not $installedRole -and -not $Isolated -and -not $NoComputerUse) {
            $adapter = Join-Path $tmp 'bin\computer-use-adapter.exe'
            if (Test-Path -LiteralPath $adapter -PathType Leaf) {
                Copy-Item -LiteralPath $adapter -Destination $BinDir -Force
                $script:SlotAdapterInstalled = $true
            }
        }
        if ($LocalHub) {
            # The admin UI and public payloads ride in the same archive.
            foreach ($name in @('admin', 'openapi.yaml', 'custom-gpt-instructions.md')) {
                $src = Get-ChildItem -Path $tmp -Recurse -Filter $name | Select-Object -First 1
                if ($src) {
                    New-Item -ItemType Directory -Force -Path $PublicDir | Out-Null
                    if ($src.PSIsContainer) {
                        Copy-Item -LiteralPath $src.FullName -Destination (Join-Path $PublicDir $name) -Recurse -Force
                    } else {
                        Copy-Item -LiteralPath $src.FullName -Destination (Join-Path $PublicDir $name) -Force
                    }
                }
            }
        }
    } finally {
        Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }
}

function Write-Config {
    Set-Content -Path $HubPublicKeyFile -Value $HubPublicKey -Encoding ASCII
    $queueEnabled = if ($ShellmcpTransport -eq 'polling') { '1' } else { '0' }
    $agentEnv = @(
        "SHELLMCP_TOKEN=$ShellmcpToken",
        "SHELL_TOKEN=$ShellmcpToken",
        "HUB_URL=$HubUrl",
        "SHELLMCP_PORT=$ShellmcpPort",
        "SHELLMCP_HOST=$ShellmcpBind",
        "SHELLMCP_TRANSPORT=$ShellmcpTransport",
        "SHELLMCP_URL=$ShellmcpUrl",
        "SHELLMCP_NAME=$ShellmcpName",
        "SHELL_NAME=$ShellmcpName",
        "SHELLMCP_IDENTITY_DIR=$IdentityDir",
        "SHELL_IDENTITY_DIR=$IdentityDir",
        "SHELL_SPOOL_DIR=$SpoolDir",
        "SHELLMCP_SPOOL_DIR=$SpoolDir",
        "SHELL_OUTBOX_DIR=$OutboxDir",
        "SHELLMCP_OUTBOX_DIR=$OutboxDir",
        "SHELLMCP_QUEUE=$queueEnabled",
        "HUB_PUBLIC_KEY_FILE=$HubPublicKeyFile",
        "SHELLMCP_SERVICE_NAME=$TaskName",
        "SHELLMCP_SERVICE_SCOPE=$(if ($UserMode) { 'user' } else { 'system' })",
        "SHELLMCP_AUTO_UPDATE=$(if ($LocalHub) { '0' } elseif ($saved.ContainsKey('SHELLMCP_AUTO_UPDATE')) { $saved.SHELLMCP_AUTO_UPDATE } else { '1' })",
        "SHELLMCP_UPDATE_INTERVAL_S=3600",
        "SHELLMCP_UPDATE_MANIFEST_URL=$HubUrl/artifacts/shellmcp.json",
        "SHELLMCP_UPDATE_TOKEN=$ShellmcpToken"
    )
    if ($Isolated) {
        $mode = if ($queueEnabled -eq '1') { 'long_poll' } else { 'webhook' }
        $agentEnv += @(
            "SHELL_TOKEN=$ShellmcpToken",
            "SHELL_PORT=$ShellmcpPort",
            "SHELL_HOST=$ShellmcpBind",
            "SHELL_URL=$ShellmcpUrl",
            "SHELL_QUEUE=$queueEnabled",
            "SHELL_MODE=$mode",
            "SHELLMCP_MODE=$mode",
            "QUEUE_URL=$HubUrl/queue",
            "SHELLMCP_QUEUE_URL=$HubUrl/queue",
            "HUB_PUBLIC_KEY=$HubPublicKey",
            "SHELLMCP_MCP_CONFIG=$McpConfigFile",
            "GPTADMIN_MCP_CONFIG=$McpConfigFile",
            "GPTADMIN_MCP_AGENTS_DIR=$McpConfigFile",
            "SHELLMCP_AUDIT_LOG=$LogDir\execution.jsonl",
            "SHELLMCP_LEGACY_MANIFEST_UPDATE=0"
        )
        Set-Content -LiteralPath $McpConfigFile -Value '[]' -Encoding ASCII
    }
    if ($Isolated -or $InstallerArguments.ContainsKey('LatestBuild')) {
        $agentEnv += "SHELLMCP_LATEST_BUILD=$(if ($LatestBuild -gt 0) { $LatestBuild } else { '' })"
    }
    if ($Isolated -or $InstallerArguments.ContainsKey('DisableSelfRepair')) {
        $agentEnv += "SHELLMCP_SELF_REPAIR_DISABLE=$(if ($DisableSelfRepair) { '1' } else { '0' })"
    }
    if ($LocalHub) {
        $agentEnv += @(
            "GPTADMIN_ROOT=$InstallDir",
            "GPTADMIN_CONFIG_DIR=$ConfigDir",
            "GPTADMIN_PUBLIC_DIR=$PublicDir",
            "GPTADMIN_HUB_HOST=127.0.0.1",
            "GPTADMIN_HUB_PORT=$HubPort",
            "PUBLIC_ORIGIN=$HubUrl",
            "GPTADMIN_STANDALONE=1",
            "CTL_TOKEN=$CtlToken",
            "ADMIN_PASSWORD=$AdminPassword",
            "OAUTH_CLIENT_SECRET=$OAuthClientSecret"
        )
        @("Bez Hands Full", "Admin URL: $HubUrl/admin", "Connect: $HubUrl/connect", "AdminPassword: $AdminPassword") |
            Set-Content -Path $CredentialsFile -Encoding UTF8
    }
    # Preserve explicit peer, profile and transport options set by the operator.
    $merged = @{} + $saved
    if ($LocalHub) {
        foreach ($key in @('MCP_RESOURCE', 'GPTADMIN_NODE_PUBLIC_URL')) {
            $value = [Environment]::GetEnvironmentVariable($key, 'Process')
            if (-not $merged.ContainsKey($key) -and $value) { $merged[$key] = $value }
        }
    }
    if (-not $Isolated) {
        $choices = @{ BROWSER_USE=$NoBrowserUse; COMPUTER_USE=$NoComputerUse; SECRETS=$NoSecrets }
        foreach ($slot in $choices.Keys) {
            $key = "GPTADMIN_SLOT_$slot"
            if ($choices[$slot]) { $merged[$key] = 'disabled' }
            elseif (-not $installedRole) { $merged[$key] = 'inherit' }
        }
        # Never start a desktop provider as SYSTEM or under the elevated wizard.
        $adapter = Join-Path $BinDir 'computer-use-adapter.exe'
        if ($script:SlotAdapterInstalled -and -not $installedRole -and -not $NoComputerUse -and $UserMode -and -not $IsAdmin -and
            (Test-Path -LiteralPath $adapter -PathType Leaf) -and -not (Test-Path -LiteralPath $McpConfigFile)) {
            $prefix = Join-Path $InstallDir 'providers\agent-desktop'
            $prepared = & $adapter prepare --prefix $prefix | ConvertFrom-Json
            if ($LASTEXITCODE -eq 0 -and $prepared.command -eq (Join-Path $prefix 'agent-desktop.exe')) {
                $child = @{ref='agent-desktop';name='agent-desktop';transport='stdio';enabled=$true;command=$prepared.command;args=@('mcp')}
                [IO.File]::WriteAllText($McpConfigFile, (ConvertTo-Json -InputObject @($child) -Compress), [Text.UTF8Encoding]::new($false))
                $merged.SHELLMCP_MCP_CONFIG = $McpConfigFile
                $merged.SHELLMCP_HEARTBEAT = '1'
            } else { Write-Warning 'Desktop provider unavailable. Check the user session and platform prerequisites.' }
        }
    }
    foreach ($line in $agentEnv) {
        $kv = $line -split '=', 2
        $merged[$kv[0]] = $kv[1]
    }
    if ($LocalHub) {
        if ($saved.PUBLIC_ORIGIN) { $merged.PUBLIC_ORIGIN = $saved.PUBLIC_ORIGIN }
        elseif ($env:PUBLIC_ORIGIN) { $merged.PUBLIC_ORIGIN = $env:PUBLIC_ORIGIN }
    }
    if (-not $LocalHub) {
        foreach ($key in @('ADMIN_PASSWORD', 'CTL_TOKEN', 'OAUTH_CLIENT_SECRET', 'MCP_RELAY_ENROLLMENT_PASSWORD', 'GPTADMIN_MCP_RELAY_ENROLLMENT_PASSWORD')) { $merged.Remove($key) }
    }
    $merged.GetEnumerator() | Sort-Object Key | ForEach-Object { "$($_.Key)=$($_.Value)" } |
        Set-Content -LiteralPath $EnvFile -Encoding UTF8

    @"
@echo off
if /i "%~1"=="--runtime" goto runtime
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%~dp0run_$runtimeBase.ps1"
exit /b %errorlevel%
:runtime
"%~dp0bin\$runtimeName.exe" >> "%~dp0logs\$runtimeBase.task.log" 2>&1
exit /b %errorlevel%
"@ | Set-Content -Path $BatchScript -Encoding ASCII

    @'
$ErrorActionPreference = 'Stop'
if ((Test-Path -LiteralPath (Join-Path $PSScriptRoot 'config\reader.pending')) -and -not (Test-Path -LiteralPath (Join-Path $PSScriptRoot 'config\reader.confirmed'))) { exit 1 }
$base = ([IO.Path]::GetFileNameWithoutExtension($PSCommandPath)).Substring(4)
Get-Content -LiteralPath (Join-Path $PSScriptRoot "$base.env") | ForEach-Object {
    $parts = $_ -split '=', 2
    if ($parts.Length -eq 2 -and $parts[0]) {
        if ($parts[1].Length) { Set-Item -LiteralPath ("Env:" + $parts[0]) -Value $parts[1] }
        else { Remove-Item -LiteralPath ("Env:" + $parts[0]) -ErrorAction SilentlyContinue }
    }
}
if ($base -eq 'shellmcp') {
    foreach ($key in @('ADMIN_PASSWORD', 'CTL_TOKEN', 'OAUTH_CLIENT_SECRET', 'MCP_RELAY_ENROLLMENT_PASSWORD', 'GPTADMIN_MCP_RELAY_ENROLLMENT_PASSWORD')) {
        Remove-Item -LiteralPath ("Env:" + $key) -ErrorAction SilentlyContinue
    }
}
# Windows PowerShell 5.1 treats native stderr as a terminating error under Stop.
# Let cmd.exe append the two native streams, including normal startup diagnostics.
& (Join-Path $PSScriptRoot "run_$base.cmd") '--runtime'
exit $LASTEXITCODE
'@ | Set-Content -Path $RunScript -Encoding UTF8
}

function Install-UserStartup {
    param([string]$Batch, [string]$Startup)
    New-Item -ItemType Directory -Force -Path (Split-Path $Startup) | Out-Null
    @(
        '@echo off',
        "call `"$Batch`""
    ) | Set-Content -Path $Startup -Encoding ASCII
}

function Install-Task {
    param([string]$Name, [string]$Run, [string]$Batch, [string]$Startup)
    if ($UserMode -and (Test-Path -LiteralPath $Startup) -and -not (Get-Content -LiteralPath $Startup -Raw).Contains($Batch)) {
        throw "Startup launcher $Startup belongs to another installation."
    }
    # Per-user startup is deliberately Task-Scheduler-free. This works from
    # normal interactive shells and restricted SSH/UAC tokens alike. System
    # installs still use a real machine Scheduled Task.
    if ($UserMode) {
        Install-UserStartup -Batch $Batch -Startup $Startup
        return 'startup'
    }
    $action = New-ScheduledTaskAction -Execute 'powershell.exe' -Argument "-NoProfile -ExecutionPolicy Bypass -File `"$Run`""
    $trigger = New-ScheduledTaskTrigger -AtStartup
    $principal = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -RunLevel Highest
    $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -ExecutionTimeLimit ([TimeSpan]::Zero)
    Register-ScheduledTask -TaskName $Name -Action $action -Trigger $trigger -Settings $settings -Principal $principal -Force -ErrorAction Stop | Out-Null
    return 'task'
}

function Wait-HubHealth {
    for ($i = 0; $i -lt 30; $i++) {
        try {
            $response = Invoke-WebRequest -UseBasicParsing -TimeoutSec 2 -Uri "$HubUrl/healthz"
            if ($response.StatusCode -eq 200) { return $true }
        } catch { }
        Start-Sleep -Seconds 1
    }
    return $false
}

function Start-VerifiedReader {
    $origin = "https://$script:PreparedReaderLabel.t.became.bezrabotnyi.com"
    Copy-Item -LiteralPath $EnvFile -Destination $readerBackup -Force
    Set-Content -LiteralPath $readerPending -Value 'pending' -Encoding ASCII
    $lines = @(Get-Content -LiteralPath $EnvFile | Where-Object { $_ -notmatch '^(PUBLIC_ORIGIN|MCP_RESOURCE|GPTADMIN_NODE_PUBLIC_URL|BEZHANDS_MANAGED_READER_IDENTITY_DIR)=' })
    $lines += @("PUBLIC_ORIGIN=$origin", "MCP_RESOURCE=$origin", "GPTADMIN_NODE_PUBLIC_URL=$origin", "BEZHANDS_MANAGED_READER_IDENTITY_DIR=$script:PreparedReaderDir")
    $lines | Set-Content -LiteralPath $EnvFile -Encoding UTF8
    $info = New-Object System.Diagnostics.ProcessStartInfo
    $info.FileName = $CurrentExe
    $info.UseShellExecute = $false
    $info.RedirectStandardInput = $true
    $info.RedirectStandardOutput = $true
    $info.CreateNoWindow = $true
    foreach ($line in $lines) {
        $parts = $line -split '=', 2
        if ($parts.Length -eq 2 -and $parts[0]) { $info.EnvironmentVariables[$parts[0]] = $parts[1] }
    }
    $info.EnvironmentVariables['BEZHANDS_READER_PROVISIONAL'] = '1'
    $info.EnvironmentVariables['BEZHANDS_READER_COMMIT_MARKER'] = $readerConfirmed
    $process = New-Object System.Diagnostics.Process
    $process.StartInfo = $info
    $started = $false
    try {
        if (-not $process.Start()) { throw 'Could not start provisional Reader.' }
        $started = $true
        $deadline = [DateTime]::UtcNow.AddSeconds(90)
        $verified = $false
        while ([DateTime]::UtcNow -lt $deadline -and -not $process.HasExited) {
            $oldPreference = $ErrorActionPreference
            try { $ErrorActionPreference = 'Continue'; & $script:PreparedReaderHelper verify $script:PreparedReaderDir 2>$null | Out-Null; $verified = $LASTEXITCODE -eq 0 }
            finally { $ErrorActionPreference = $oldPreference }
            if ($verified) { break }
            Start-Sleep -Seconds 1
        }
        if (-not $verified) { throw 'Reader issuer could not be verified; publication was withdrawn.' }
        $process.StandardInput.Write("CONFIRM`n")
        $process.StandardInput.Flush()
        $acknowledged = $false
        $ackDeadline = [DateTime]::UtcNow.AddSeconds(15)
        for ($count = 0; $count -lt 1000 -and [DateTime]::UtcNow -lt $ackDeadline; $count++) {
            $ack = $process.StandardOutput.ReadLineAsync()
            $remaining = [Math]::Max(1, [int]($ackDeadline - [DateTime]::UtcNow).TotalMilliseconds)
            if (-not $ack.Wait($remaining) -or $null -eq $ack.Result) { break }
            if ($ack.Result -ceq 'READER_CONFIRMED') { $acknowledged = $true; break }
        }
        if (-not $acknowledged -or -not (Test-Path -LiteralPath $readerConfirmed)) { throw 'Reader confirmation failed; publication was withdrawn.' }
        $process.StandardInput.Close()
        return $process
    } catch {
        if ($started -and -not $process.HasExited) { $process.Kill(); $process.WaitForExit() }
        Remove-Item -LiteralPath $readerConfirmed -Force -ErrorAction SilentlyContinue
        Copy-Item -LiteralPath $readerBackup -Destination $EnvFile -Force
        throw
    }
}

function Get-LegacyLaunchers {
    if (-not $LocalHub -or -not $previousHub.Count) { return }
    $oldShellName = $previousAgent.SHELLMCP_SERVICE_NAME
    if (-not $oldShellName) { $oldShellName = 'gptadmin-shellmcp' + $(if ($UserMode) { "-$env:USERNAME" }) }
    foreach ($base in @('shellmcp', 'hub')) {
        $oldRun = Join-Path $InstallDir "run_$base.ps1"
        $oldBatch = Join-Path $InstallDir "run_$base.cmd"
        $oldTask = if ($base -eq 'hub') { $oldShellName -replace '^gptadmin-shellmcp','gptadmin-hub' } else { $oldShellName }
        $oldStartup = Join-Path $StartupDir "gptadmin-$base.cmd"
        if ($UserMode) {
            if ((Test-Path -LiteralPath $oldStartup) -and (Get-Content -Raw -LiteralPath $oldStartup).Contains($oldBatch)) {
                [pscustomobject]@{ Name=$oldTask; Path=$oldStartup; Batch=$oldBatch; User=$true }
            }
        } else {
            $task = Get-ScheduledTask -TaskName $oldTask -ErrorAction SilentlyContinue
            if ($task -and ([string]$task.Actions.Arguments).Contains(('"{0}"' -f $oldRun))) {
                [pscustomobject]@{ Name=$oldTask; Path=$oldRun; User=$false }
            }
        }
    }
}

if (-not $UserMode) { Require-Admin }

if ($Uninstall) {
    if ($UserMode) {
        if ((Test-Path -LiteralPath $StartupScript) -and (Get-Content -Raw -LiteralPath $StartupScript).Contains($BatchScript)) {
            Remove-Item -LiteralPath $StartupScript -Force
        }
    } else {
        $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
        if ($task -and ([string]$task.Actions.Arguments).Contains(('"{0}"' -f $RunScript))) {
            Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction Stop
        }
    }
    Stop-OwnedRuntime -Name $runtimeName -Path $CurrentExe
    exit 0
}

$script:SlotAdapterInstalled = $false
$script:PreparedReaderLabel = $null
$script:PreparedReaderDir = $null
$script:PreparedReaderHelper = $null
if ($LocalHub -and $saved.BEZHANDS_MANAGED_READER_IDENTITY_DIR) {
    if (-not $UserMode -and -not $IsSystemPrincipal) { throw 'Cannot safely verify the existing SYSTEM Reader identity from this installer principal; the existing service was not changed.' }
    $ReaderIdentityHelper = Join-Path $BinDir 'gptadmin-reader-identity.exe'
    if (-not (Test-Path -LiteralPath $ReaderIdentityHelper -PathType Leaf)) { throw 'Configured Reader identity helper is missing; the existing service was not changed.' }
    $ReaderIdentityDir = $saved.BEZHANDS_MANAGED_READER_IDENTITY_DIR
    $readerLabel = & $ReaderIdentityHelper inspect $ReaderIdentityDir
    if ($LASTEXITCODE -ne 0 -or $readerLabel -cnotmatch '^u-[0-9a-f]{32}$') { throw 'Configured Reader identity is unavailable; the existing service was not changed.' }
    $readerOrigin = "https://$readerLabel.t.became.bezrabotnyi.com"
    if ($saved.PUBLIC_ORIGIN -cne $readerOrigin -or ($saved.MCP_RESOURCE -and $saved.MCP_RESOURCE -cne $readerOrigin) -or ($saved.GPTADMIN_NODE_PUBLIC_URL -and $saved.GPTADMIN_NODE_PUBLIC_URL -cne $readerOrigin)) { throw 'Configured Reader origin conflicts with its identity; the existing service was not changed.' }
}
$priorTaskXml = $null
$priorTaskRunning = $false
$priorSystemEnv = $null
$priorSystemExe = $false
if (-not $UserMode -and $IsSystemPrincipal -and $LocalHub) {
    $priorTask = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    if ($priorTask -and ([string]$priorTask.Actions.Arguments).Contains(('"{0}"' -f $RunScript))) {
        $priorTaskXml = Export-ScheduledTask -TaskName $TaskName -ErrorAction Stop
        $priorTaskRunning = [string]$priorTask.State -eq 'Running'
    }
    if (Test-Path -LiteralPath $EnvFile -PathType Leaf) { $priorSystemEnv = [IO.File]::ReadAllBytes($EnvFile) }
    $priorSystemExe = Test-Path -LiteralPath $CurrentExe -PathType Leaf
    if ($priorTaskRunning -and ($saved.BEZHANDS_MANAGED_READER_IDENTITY_DIR -or
        ((Test-Path -LiteralPath (Join-Path $ConfigDir 'reader\reader.key')) -and (-not $saved.PUBLIC_ORIGIN -or (Test-LoopbackUrl $saved.PUBLIC_ORIGIN)) -and -not $saved.MCP_RESOURCE -and -not $saved.GPTADMIN_NODE_PUBLIC_URL))) {
        Write-Warning 'The existing SYSTEM service was left running and unchanged; Reader activation was not attempted.'
        return
    }
}
Assert-IsolatedTarget
Download-And-InstallArtifact
Write-Config

$legacyLaunchers = @(Get-LegacyLaunchers)
foreach ($old in $legacyLaunchers) {
    if (-not $old.User) { Stop-ScheduledTask -TaskName $old.Name -ErrorAction Stop }
}
if ($legacyLaunchers.Count) {
    foreach ($oldName in @('shellmcp', 'gptadmin-hub')) {
        Stop-OwnedRuntime -Name $oldName -Path (Join-Path $BinDir "$oldName.exe")
    }
}
$priorStartup = if ($UserMode -and $script:PreparedReaderLabel -and (Test-Path -LiteralPath $StartupScript -PathType Leaf)) { [IO.File]::ReadAllBytes($StartupScript) } else { $null }
$readerProcess = $null
try {
    $backend = Install-Task -Name $TaskName -Run $RunScript -Batch $BatchScript -Startup $StartupScript
    if (-not $NoStart) {
        if ($script:PreparedReaderLabel) { $readerProcess = Start-VerifiedReader }
        elseif ($backend -eq 'task') { Start-ScheduledTask -TaskName $TaskName }
        else { Start-Process -FilePath 'powershell.exe' -WindowStyle Hidden -ArgumentList @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', ('"{0}"' -f $RunScript)) }
        if ($LocalHub -and -not (Wait-HubHealth)) { throw "Bez Hands Full did not become healthy at $HubUrl/healthz." }
        $deadline = [DateTime]::UtcNow.AddSeconds(30)
        while (-not @(Get-OwnedProcess -Name $runtimeName -Path $CurrentExe).Count -and [DateTime]::UtcNow -lt $deadline) {
            Start-Sleep -Milliseconds 250
        }
        Start-Sleep -Seconds 3
        if (@(Get-OwnedProcess -Name $runtimeName -Path $CurrentExe).Count -lt 1) {
            throw "$runtimeName did not remain running after install. Check $LogDir\$runtimeBase.task.log"
        }
        if ($readerProcess) { Remove-Item -LiteralPath $readerPending, $readerBackup -Force -ErrorAction SilentlyContinue }
    }
} catch {
    if ($script:PreparedReaderLabel -and -not $NoStart) {
        if ($readerProcess -and -not $readerProcess.HasExited) { $readerProcess.Kill(); $readerProcess.WaitForExit() }
        Remove-Item -LiteralPath $readerConfirmed -Force -ErrorAction SilentlyContinue
        if (Test-Path -LiteralPath $readerBackup) { Copy-Item -LiteralPath $readerBackup -Destination $EnvFile -Force }
        if ($UserMode) {
            if ($null -ne $priorStartup) { [IO.File]::WriteAllBytes($StartupScript, [byte[]]$priorStartup) }
            else { Remove-Item -LiteralPath $StartupScript -Force -ErrorAction SilentlyContinue }
        } else {
            if ($priorSystemExe -and (Test-Path -LiteralPath "$CurrentExe.bak" -PathType Leaf)) { Copy-Item -LiteralPath "$CurrentExe.bak" -Destination $CurrentExe -Force }
            if ($null -ne $priorSystemEnv) { [IO.File]::WriteAllBytes($EnvFile, [byte[]]$priorSystemEnv) }
            if ($priorTaskXml) {
                Register-ScheduledTask -TaskName $TaskName -Xml $priorTaskXml -Force -ErrorAction Stop | Out-Null
                if ($priorTaskRunning) { Start-ScheduledTask -TaskName $TaskName -ErrorAction Stop }
            } else {
                Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction SilentlyContinue
            }
        }
        Remove-Item -LiteralPath $readerPending, $readerBackup -Force -ErrorAction SilentlyContinue
    }
    if ($legacyLaunchers.Count) {
        if ($UserMode) { Remove-Item -LiteralPath $StartupScript -Force -ErrorAction SilentlyContinue }
        else { Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction SilentlyContinue }
        Stop-OwnedRuntime -Name $runtimeName -Path $CurrentExe
        foreach ($old in $legacyLaunchers) {
            if ($old.User) { Start-Process -FilePath $old.Batch -WindowStyle Hidden }
            else { Start-ScheduledTask -TaskName $old.Name }
        }
    }
    throw
}
foreach ($old in $legacyLaunchers) {
    if ($old.User) { Remove-Item -LiteralPath $old.Path -Force }
    else { Unregister-ScheduledTask -TaskName $old.Name -Confirm:$false }
}
Write-Host "Installed Bez Hands $(if ($LocalHub) { 'Full' } else { 'Client' })"
Write-Host "TaskName: $TaskName"
Write-Host "InstallDir: $InstallDir"
Write-Host "Exe: $CurrentExe"
Write-Host "HubUrl: $HubUrl"
if ($LocalHub) {
    Write-Host "AdminUrl: $HubUrl/admin"
    Write-Host "CredentialsFile: $CredentialsFile"
    Write-Host "MCP clients: use the Connect page at $HubUrl/connect"
} else {
    Write-Host "NextStep: the Hub lists this machine as pending server 'shell:$ShellmcpName'; ask the Hub admin to approve it."
}
