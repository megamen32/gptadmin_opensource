#Requires -Version 7
param([Parameter(Mandatory=$true)][string]$IdentityHelper)
$ErrorActionPreference = 'Stop'
$root = Join-Path ([IO.Path]::GetTempPath()) ('reader-upgrade-test-' + [guid]::NewGuid().ToString('N'))
try {
    $env:LOCALAPPDATA = Join-Path $root 'localappdata'; $env:ProgramData = Join-Path $root 'programdata'
    $env:COMPUTERNAME = 'synthetic'; $env:USERNAME = 'synthetic'; $env:QA_READER_IDENTITY_HELPER = $IdentityHelper
    $env:PUBLIC_ORIGIN = ''; $env:MCP_RESOURCE = ''; $env:GPTADMIN_NODE_PUBLIC_URL = ''
    $source = Join-Path $root 'source'; New-Item -ItemType Directory -Force (Join-Path $source 'bin') | Out-Null
    Set-Content (Join-Path $source 'bin/gptadmin-node.exe') 'new-runtime'
    $archive = Join-Path $root 'full.zip'; Compress-Archive -Path (Join-Path $source '*') -DestinationPath $archive
    $script = [IO.File]::ReadAllText((Resolve-Path (Join-Path $PSScriptRoot '../../../deploy/install_win.ps1')))
    $script = $script.Replace('$IsAdmin = Test-Admin', '$IsAdmin = $false')
    $script = $script.Replace('& $ReaderIdentityHelper inspect $ReaderIdentityDir', '& $env:QA_READER_IDENTITY_HELPER inspect $ReaderIdentityDir')
    $fixture = Join-Path $root 'installer.ps1'; [IO.File]::WriteAllText($fixture, $script)
    $systemFixture = Join-Path $root 'installer-system.ps1'; [IO.File]::WriteAllText($systemFixture, $script.Replace('$IsAdmin = $false', '$IsAdmin = $true'))
    $principalScript = $script.Replace('$IsAdmin = $false', '$IsAdmin = $true').Replace('$IsSystemPrincipal = Test-SystemPrincipal', '$IsSystemPrincipal = $true')
    $principalScript = $principalScript.Replace('$priorTaskXml = $null', @'
function Get-ScheduledTask { return $null }
function New-ScheduledTaskAction { return @{} }
function New-ScheduledTaskTrigger { return @{} }
function New-ScheduledTaskPrincipal { return @{} }
function New-ScheduledTaskSettingsSet { return @{} }
function Register-ScheduledTask { }
$priorTaskXml = $null
'@)
    $principalFixture = Join-Path $root 'installer-system-principal.ps1'; [IO.File]::WriteAllText($principalFixture, $principalScript)
    function Check([string]$kind) {
        $install = Join-Path $root $kind; $bin = Join-Path $install 'bin'; $dir = Join-Path $install 'config/reader'
        New-Item -ItemType Directory -Force $bin | Out-Null
        [IO.File]::WriteAllText((Join-Path $bin 'gptadmin-node.exe'), 'old-runtime')
        [IO.File]::WriteAllText((Join-Path $bin 'gptadmin-reader-identity.exe'), 'existing-helper')
        $origin = 'https://u-00000000000000000000000000000000.t.became.bezrabotnyi.com'
        if ($kind -ne 'missing') {
            New-Item -ItemType Directory -Force (Split-Path $dir) | Out-Null
            $label = & $IdentityHelper prepare $dir
            if ($LASTEXITCODE -ne 0) { throw 'Fixture identity creation failed' }
            $origin = "https://$label.t.became.bezrabotnyi.com"
            if ($kind -eq 'corrupt') { [IO.File]::WriteAllText((Join-Path $dir 'reader.key'), 'invalid') }
            if ($kind -eq 'mismatch') { $origin = 'https://other.example.invalid' }
            if ($kind -eq 'missing-helper') { Remove-Item -LiteralPath (Join-Path $bin 'gptadmin-reader-identity.exe') }
        }
        $envFile = Join-Path $install 'node.env'
        [IO.File]::WriteAllLines($envFile, @("BEZHANDS_MANAGED_READER_IDENTITY_DIR=$dir", "PUBLIC_ORIGIN=$origin", "MCP_RESOURCE=$origin"))
        $before = [IO.File]::ReadAllText($envFile)
        $beforeKey = if ($kind -in @('valid', 'valid-system')) { [IO.File]::ReadAllBytes((Join-Path $dir 'reader.key')) } else { $null }
        $env:APPDATA = Join-Path $install 'appdata'
        if ($kind -eq 'valid-system') {
            & (Get-Process -Id $PID).Path -NoProfile -File $principalFixture -System -Role node -InstallDir $install -PackageUrl $archive -NoStart -NoBrowserUse -NoComputerUse -NoSecrets 2>$null | Out-Null
        } elseif ($kind -eq 'system') {
            & (Get-Process -Id $PID).Path -NoProfile -File $systemFixture -System -Role node -InstallDir $install -PackageUrl $archive -NoStart -NoBrowserUse -NoComputerUse -NoSecrets 2>$null | Out-Null
        } else {
            & (Get-Process -Id $PID).Path -NoProfile -File $fixture -User -Role node -InstallDir $install -PackageUrl $archive -NoStart -NoBrowserUse -NoComputerUse -NoSecrets 2>$null | Out-Null
        }
        if ($kind -notin @('valid', 'valid-system')) {
            if ($LASTEXITCODE -eq 0) { throw "Configured $kind Reader accepted" }
            if ([IO.File]::ReadAllText($envFile) -cne $before -or [IO.File]::ReadAllText((Join-Path $bin 'gptadmin-node.exe')) -cne 'old-runtime') { throw "Configured $kind Reader modified existing service" }
            if ($kind -eq 'corrupt' -and [IO.File]::ReadAllText((Join-Path $dir 'reader.key')) -cne 'invalid') { throw 'Corrupt key was replaced' }
            return
        }
        if ($LASTEXITCODE -ne 0) { throw 'Valid configured Reader rejected' }
        if (-not [Linq.Enumerable]::SequenceEqual([byte[]]$beforeKey, [byte[]][IO.File]::ReadAllBytes((Join-Path $dir 'reader.key')))) { throw 'Configured Reader identity changed' }
        $lines = Get-Content -LiteralPath $envFile
        if ($lines -cnotcontains "PUBLIC_ORIGIN=$origin" -or $lines -cnotcontains "MCP_RESOURCE=$origin" -or $lines -cnotcontains "BEZHANDS_MANAGED_READER_IDENTITY_DIR=$dir") { throw 'Valid Reader configuration changed' }
    }
    foreach ($case in @('missing','corrupt','mismatch','missing-helper','system','valid','valid-system')) { Check $case }
    Write-Host 'PASS: existing Reader identity and origins are checked before changing the service'
} finally { Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue }
