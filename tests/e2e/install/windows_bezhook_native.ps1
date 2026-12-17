#Requires -Version 5.1
param([Parameter(Mandatory=$true)][string]$PackageZip)
$ErrorActionPreference = 'Stop'
if ($env:OS -ne 'Windows_NT' -or $env:GPTADMIN_DISPOSABLE_WINDOWS_VM -cne 'yes') {
    throw 'Run only in an authorized disposable Windows VM with GPTADMIN_DISPOSABLE_WINDOWS_VM=yes.'
}
$root = Join-Path ([IO.Path]::GetTempPath()) ('bezhook-native-' + [guid]::NewGuid().ToString('N'))
$installer = (Resolve-Path (Join-Path $PSScriptRoot '../../../deploy/install_win.ps1')).Path
$originalPath = [Environment]::GetEnvironmentVariable('Path', 'User')
$originalAppData = $env:APPDATA
try {
    $env:APPDATA = Join-Path $root 'appdata'
    $install = Join-Path $root 'install'
    & $installer -User -Role node -InstallDir $install -PackageUrl $PackageZip -NoStart -NoComputerUse -NoBrowserUse -NoSecrets
    $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
    if (($userPath -split ';') -notcontains (Join-Path $install 'bin')) { throw 'Installed bin missing from persistent user PATH' }
    $env:Path = [Environment]::GetEnvironmentVariable('Path', 'Machine') + ';' + $userPath
    $resolved = & powershell.exe -NoProfile -Command '(Get-Command bezhook.exe -CommandType Application).Source'
    if ($LASTEXITCODE -ne 0 -or $resolved -ine (Join-Path $install 'bin/bezhook.exe')) { throw 'Fresh PowerShell did not resolve the installed command; check for foreign precedence' }
    & $installer -User -Role node -InstallDir $install -PackageUrl $PackageZip -NoStart -NoComputerUse -NoBrowserUse -NoSecrets
    if ([Environment]::GetEnvironmentVariable('Path', 'User') -cne $userPath) { throw 'Rerun changed user PATH' }
    Write-Host 'PASS: real Windows user PATH persisted and fresh PowerShell resolved BezHook; rerun stable'
} finally {
    [Environment]::SetEnvironmentVariable('Path', $originalPath, 'User')
    $env:APPDATA = $originalAppData
    Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
}
