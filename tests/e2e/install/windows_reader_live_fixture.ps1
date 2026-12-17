#Requires -Version 7
param([string]$Root, [string]$IdentityDir, [string]$Node, [string]$Helper, [int]$HubPort, [int]$ShellPort, [string]$Mode)
$ErrorActionPreference = 'Stop'
$env:APPDATA = Join-Path $Root 'appdata'; $env:LOCALAPPDATA = Join-Path $Root 'localappdata'
$env:ProgramData = Join-Path $Root 'programdata'; $env:COMPUTERNAME = 'fixture'; $env:USERNAME = 'fixture'
$env:PUBLIC_ORIGIN = ''; $env:MCP_RESOURCE = ''; $env:GPTADMIN_NODE_PUBLIC_URL = ''
$env:GPTADMIN_MESH_MODE = 'off'; $env:GPTADMIN_AUTH_MODE = 'legacy'
$env:QA_SYSTEM_TASK = Join-Path $Root 'scheduled-task'
$install = Join-Path $Root 'install'; $source = Join-Path $Root 'source'
New-Item -ItemType Directory -Force (Join-Path $source 'bin'), (Join-Path $install 'config/reader') | Out-Null
& chmod 700 (Join-Path $install 'config/reader')
if (-not (Test-Path -LiteralPath (Join-Path $install 'config/reader/reader.key'))) {
    Copy-Item -LiteralPath (Join-Path $IdentityDir 'reader.key') -Destination (Join-Path $install 'config/reader/reader.key')
}
& chmod 600 (Join-Path $install 'config/reader/reader.key')
Copy-Item -LiteralPath $Node -Destination (Join-Path $source 'bin/gptadmin-node.exe')
Copy-Item -LiteralPath $Helper -Destination (Join-Path $source 'bin/gptadmin-reader-identity.exe')
$archive = Join-Path $Root 'full.zip'; Compress-Archive -Path (Join-Path $source '*') -DestinationPath $archive -Force
$original = [IO.File]::ReadAllText((Resolve-Path (Join-Path $PSScriptRoot '../../../deploy/install_win.ps1')))
$systemFixture = $env:QA_INSTALLER_SYSTEM -eq '1'
$adapted = $original.Replace('$IsAdmin = Test-Admin', $(if ($systemFixture) { '$IsAdmin = $true' } else { '$IsAdmin = $false' }))
if ($systemFixture) { $adapted = $adapted.Replace('$IsSystemPrincipal = Test-SystemPrincipal', '$IsSystemPrincipal = $true') }
$adapted = $adapted.Replace("Copy-Item -LiteralPath `$exe.FullName -Destination `$CurrentExe -Force", "Copy-Item -LiteralPath `$exe.FullName -Destination `$CurrentExe -Force; & chmod +x `$CurrentExe")
$adapted = $adapted.Replace("Copy-Item -LiteralPath `$identitySource -Destination `$ReaderIdentityHelper", "Copy-Item -LiteralPath `$identitySource -Destination `$ReaderIdentityHelper; & chmod +x `$ReaderIdentityHelper")
$adapted = $adapted.Replace('$priorTaskXml = $null', @'
function Get-OwnedProcess { return @([pscustomobject]@{ Id = 1 }) }
function Stop-OwnedRuntime { }
function Get-ScheduledTask { if (Test-Path $env:QA_SYSTEM_TASK) { return [pscustomobject]@{ Actions = [pscustomobject]@{ Arguments = ('"{0}"' -f $RunScript) }; State = 'Ready' } } }
function Stop-ScheduledTask { }
function New-ScheduledTaskAction { return @{} }
function New-ScheduledTaskTrigger { return @{} }
function New-ScheduledTaskPrincipal { return @{} }
function New-ScheduledTaskSettingsSet { return @{} }
function Export-ScheduledTask { return [IO.File]::ReadAllText($env:QA_SYSTEM_TASK) }
function Register-ScheduledTask { param($TaskName, $Action, $Trigger, $Settings, $Principal, $Xml, [switch]$Force, $ErrorAction); [IO.File]::WriteAllText($env:QA_SYSTEM_TASK, $(if ($Xml) { $Xml } else { 'new-task' })) }
function Unregister-ScheduledTask { Remove-Item -LiteralPath $env:QA_SYSTEM_TASK -Force -ErrorAction SilentlyContinue }
function Start-ScheduledTask { }
$priorTaskXml = $null
'@)
$adapted = $adapted.Replace('$started = $true', '$started = $true; [Console]::WriteLine("CANDIDATE_PID " + $process.Id); if ($env:QA_INSTALLER_ABORT -eq "1") { Start-Sleep -Seconds 120 }')
if ($Mode -eq 'mismatch') { $adapted = $adapted.Replace('[DateTime]::UtcNow.AddSeconds(90)', '[DateTime]::UtcNow.AddSeconds(3)') }
$fixture = Join-Path $Root 'installer.ps1'; [IO.File]::WriteAllText($fixture, $adapted)
if ($Mode -eq 'abort') { $env:QA_INSTALLER_ABORT = '1' } else { $env:QA_INSTALLER_ABORT = '' }
if ($systemFixture) {
    & $fixture -System -Role node -InstallDir $install -PackageUrl $archive -HubPort $HubPort -ShellmcpPort $ShellPort -ShellmcpBind 127.0.0.1 -NoBrowserUse -NoComputerUse -NoSecrets
} else {
    & $fixture -User -Role node -InstallDir $install -PackageUrl $archive -HubPort $HubPort -ShellmcpPort $ShellPort -ShellmcpBind 127.0.0.1 -NoBrowserUse -NoComputerUse -NoSecrets
}
