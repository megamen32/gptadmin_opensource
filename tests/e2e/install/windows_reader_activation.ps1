#Requires -Version 7
param([switch]$SystemFixture)
$ErrorActionPreference = 'Stop'
$root = Join-Path ([IO.Path]::GetTempPath()) ('reader-activation-test-' + [guid]::NewGuid().ToString('N'))
try {
    New-Item -ItemType Directory -Force $root | Out-Null
    $env:APPDATA = Join-Path $root 'appdata'; $env:LOCALAPPDATA = Join-Path $root 'localappdata'
    $env:ProgramData = Join-Path $root 'programdata'; $env:COMPUTERNAME = 'synthetic'; $env:USERNAME = 'synthetic'
    $env:PUBLIC_ORIGIN = ''; $env:MCP_RESOURCE = ''; $env:GPTADMIN_NODE_PUBLIC_URL = ''
    $env:HOOK_TEST_PATH = Join-Path $root 'path'; [IO.File]::WriteAllText($env:HOOK_TEST_PATH, '')
    $env:QA_EVENTS = Join-Path $root 'events'
    $env:QA_TASK = Join-Path $root 'task'
    $source = Join-Path $root 'source'; New-Item -ItemType Directory -Force (Join-Path $source 'bin') | Out-Null
    @'
#!/bin/sh
echo started >> "$QA_EVENTS"
echo $$ > "$QA_EVENTS.pid"
if [ "$QA_VERIFY" = fail ]; then sleep 0.2; echo withdrawn >> "$QA_EVENTS"; exit 1; fi
IFS= read -r command || { echo withdrawn >> "$QA_EVENTS"; exit 1; }
if [ "$command" = CONFIRM ]; then : > "$BEZHANDS_READER_COMMIT_MARKER"; echo confirmed >> "$QA_EVENTS"; echo READER_CONFIRMED; while :; do sleep 1; done; fi
exit 1
'@ | Set-Content -NoNewline (Join-Path $source 'bin/gptadmin-node.exe')
    @'
#!/bin/sh
case "$1" in
  prepare|inspect) mkdir -p "$2"; touch "$2/reader.key"; echo u-0123456789abcdef0123456789abcdef ;;
  verify) echo verify >> "$QA_EVENTS"; if [ "$QA_VERIFY" = hang ]; then parent=$PPID; while kill -0 "$parent" 2>/dev/null; do sleep 0.1; done; exit 1; fi; [ "$QA_VERIFY" = ok ] ;;
  *) exit 1 ;;
esac
'@ | Set-Content -NoNewline (Join-Path $source 'bin/gptadmin-reader-identity.exe')
    $archive = Join-Path $root 'full.zip'; Compress-Archive -Path (Join-Path $source '*') -DestinationPath $archive
    $original = [IO.File]::ReadAllText((Resolve-Path (Join-Path $PSScriptRoot '../../../deploy/install_win.ps1')))
    $adapted = $original.Replace('$IsAdmin = Test-Admin', $(if ($SystemFixture) { '$IsAdmin = $true' } else { '$IsAdmin = $false' }))
    if ($SystemFixture) { $adapted = $adapted.Replace('$IsSystemPrincipal = Test-SystemPrincipal', '$IsSystemPrincipal = $true') }
    $adapted = $adapted.Replace("Copy-Item -LiteralPath `$exe.FullName -Destination `$CurrentExe -Force", "Copy-Item -LiteralPath `$exe.FullName -Destination `$CurrentExe -Force; & chmod +x `$CurrentExe")
    $adapted = $adapted.Replace("Copy-Item -LiteralPath `$identitySource -Destination `$ReaderIdentityHelper", "Copy-Item -LiteralPath `$identitySource -Destination `$ReaderIdentityHelper; & chmod +x `$ReaderIdentityHelper")
    $adapted = $adapted.Replace("[Environment]::GetEnvironmentVariable('Path', 'User')", '(Get-Content -Raw -LiteralPath $env:HOOK_TEST_PATH)')
    $adapted = $adapted.Replace("[Environment]::SetEnvironmentVariable('Path', `$newPath, 'User')", '[IO.File]::WriteAllText($env:HOOK_TEST_PATH, $newPath)')
    $adapted = $adapted.Replace('$priorTaskXml = $null', @'
function Start-Process { }
function Wait-HubHealth { return $true }
function Get-OwnedProcess { return @([pscustomobject]@{ Id = 1 }) }
function Stop-OwnedRuntime { }
function Get-ScheduledTask { if (Test-Path $env:QA_TASK) { return [pscustomobject]@{ Actions = [pscustomobject]@{ Arguments = ('"{0}"' -f $RunScript) }; State = $env:QA_TASK_STATE } } }
function Stop-ScheduledTask { }
function Start-ScheduledTask { [IO.File]::AppendAllText($env:QA_EVENTS, "prior-service-restarted`n") }
function New-ScheduledTaskAction { return @{} }
function New-ScheduledTaskTrigger { return @{} }
function New-ScheduledTaskPrincipal { return @{} }
function New-ScheduledTaskSettingsSet { return @{} }
function Export-ScheduledTask { return [IO.File]::ReadAllText($env:QA_TASK) }
function Register-ScheduledTask { param($TaskName, $Action, $Trigger, $Settings, $Principal, $Xml, [switch]$Force, $ErrorAction); [IO.File]::WriteAllText($env:QA_TASK, $(if ($Xml) { $Xml } else { 'new-task' })) }
function Unregister-ScheduledTask { Remove-Item -LiteralPath $env:QA_TASK -Force -ErrorAction SilentlyContinue }
$priorTaskXml = $null
'@)
    $fixture = Join-Path $root 'installer.ps1'; [IO.File]::WriteAllText($fixture, $adapted)
    $install = Join-Path $root 'install'; $env:QA_VERIFY = 'fail'
    $modeFlag = if ($SystemFixture) { '-System' } else { '-User' }
    if ($SystemFixture) {
        $running = Join-Path $root 'running'; New-Item -ItemType Directory -Force (Join-Path $running 'bin'), (Join-Path $running 'config/reader') | Out-Null
        [IO.File]::WriteAllText((Join-Path $running 'bin/gptadmin-node.exe'), 'running-runtime')
        [IO.File]::WriteAllText((Join-Path $running 'config/reader/reader.key'), 'running-identity')
        [IO.File]::WriteAllText((Join-Path $running 'node.env'), "PUBLIC_ORIGIN=http://127.0.0.1:9001`nOLD_SETTING=running`n")
        [IO.File]::WriteAllText($env:QA_TASK, 'running-task'); $env:QA_TASK_STATE = 'Running'
        & (Get-Process -Id $PID).Path -NoProfile -File $fixture -System -Role node -InstallDir $running -PackageUrl $archive -NoBrowserUse -NoComputerUse -NoSecrets 2>$null | Out-Null
        if ($LASTEXITCODE -ne 0 -or [IO.File]::ReadAllText((Join-Path $running 'bin/gptadmin-node.exe')) -cne 'running-runtime' -or [IO.File]::ReadAllText((Join-Path $running 'node.env')) -cne "PUBLIC_ORIGIN=http://127.0.0.1:9001`nOLD_SETTING=running`n" -or [IO.File]::ReadAllText($env:QA_TASK) -cne 'running-task') { throw 'Running system service was modified during activation' }
        Remove-Item -LiteralPath $env:QA_TASK -Force
        $env:QA_TASK_STATE = 'Ready'
    }
    if ($SystemFixture) {
        [IO.File]::WriteAllText($env:QA_TASK, 'previous-task')
        New-Item -ItemType Directory -Force (Join-Path $install 'bin'), (Join-Path $install 'config/reader') | Out-Null
        [IO.File]::WriteAllText((Join-Path $install 'bin/gptadmin-node.exe'), 'previous-runtime')
        Copy-Item (Join-Path $source 'bin/gptadmin-reader-identity.exe') (Join-Path $install 'bin/gptadmin-reader-identity.exe')
        & chmod +x (Join-Path $install 'bin/gptadmin-reader-identity.exe')
        [IO.File]::WriteAllText((Join-Path $install 'config/reader/reader.key'), 'existing-identity')
        [IO.File]::WriteAllText((Join-Path $install 'node.env'), "PUBLIC_ORIGIN=http://127.0.0.1:9001`nOLD_SETTING=preserve`n")
    }
    & (Get-Process -Id $PID).Path -NoProfile -File $fixture $modeFlag -Role node -InstallDir $install -PackageUrl $archive -NoBrowserUse -NoComputerUse -NoSecrets | Out-Null
    if ($LASTEXITCODE -eq 0) { throw 'Failed issuer verification was accepted' }
    $failedConfig = Get-Content -LiteralPath (Join-Path $install 'node.env')
    if ($failedConfig -match '^BEZHANDS_MANAGED_READER_IDENTITY_DIR=' -or $failedConfig -cnotcontains 'PUBLIC_ORIGIN=http://127.0.0.1:9001') { throw 'Failed activation did not restore configuration' }
    $startup = Join-Path $env:APPDATA 'Microsoft/Windows/Start Menu/Programs/Startup/gptadmin-node.cmd'
    if (Test-Path -LiteralPath $startup) { throw 'Failed activation left a startup launcher' }
    if ($SystemFixture -and [IO.File]::ReadAllText($env:QA_TASK) -cne 'previous-task') { throw 'Failed activation did not restore the previous scheduled task' }
    if ($SystemFixture -and ([IO.File]::ReadAllText((Join-Path $install 'bin/gptadmin-node.exe')) -cne 'previous-runtime' -or [IO.File]::ReadAllText((Join-Path $install 'node.env')) -cne "PUBLIC_ORIGIN=http://127.0.0.1:9001`nOLD_SETTING=preserve`n")) { throw 'Failed activation did not restore the previous system service' }
    Remove-Item -LiteralPath $env:QA_TASK -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath $env:QA_EVENTS -ErrorAction SilentlyContinue
    $env:QA_VERIFY = 'hang'
    $previousAppData = $env:APPDATA; $env:APPDATA = Join-Path $root 'interrupted-appdata'
    $info = [Diagnostics.ProcessStartInfo]::new((Get-Process -Id $PID).Path)
    $info.UseShellExecute = $false
    $interrupted = Join-Path $root 'interrupted'
    $info.Arguments = "-NoProfile -File `"$fixture`" $modeFlag -Role node -InstallDir `"$interrupted`" -PackageUrl `"$archive`" -NoBrowserUse -NoComputerUse -NoSecrets"
    $parent = [Diagnostics.Process]::Start($info)
    try {
        $deadline = [DateTime]::UtcNow.AddSeconds(15)
        while ([DateTime]::UtcNow -lt $deadline -and -not ((Test-Path $env:QA_EVENTS) -and ((Get-Content $env:QA_EVENTS) -contains 'verify'))) { Start-Sleep -Milliseconds 50 }
        if (-not (Test-Path $env:QA_EVENTS) -or (Get-Content $env:QA_EVENTS) -cnotcontains 'verify') { throw 'Interrupted installer did not start verification' }
        $parent.Kill(); $parent.WaitForExit()
        $deadline = [DateTime]::UtcNow.AddSeconds(5)
        while ([DateTime]::UtcNow -lt $deadline -and (Get-Content $env:QA_EVENTS) -cnotcontains 'withdrawn') { Start-Sleep -Milliseconds 50 }
        if ((Get-Content $env:QA_EVENTS) -cnotcontains 'withdrawn') { throw 'Candidate survived interrupted installer' }
        if (-not (Test-Path (Join-Path $interrupted 'config/reader.pending')) -or (Test-Path (Join-Path $interrupted 'config/reader.confirmed'))) { throw 'Interrupted transaction was not left gated for retry' }
        & (Get-Process -Id $PID).Path -NoProfile -File (Join-Path $interrupted 'run_node.ps1') | Out-Null
        if ($LASTEXITCODE -eq 0) { throw 'Interrupted startup launcher was not gated' }
    } finally { if (-not $parent.HasExited) { $parent.Kill(); $parent.WaitForExit() }; $parent.Dispose() }
    $env:QA_VERIFY = 'ok'
    & (Get-Process -Id $PID).Path -NoProfile -File $fixture $modeFlag -Role node -InstallDir $interrupted -PackageUrl $archive -NoBrowserUse -NoComputerUse -NoSecrets | Out-Null
    if ($LASTEXITCODE -ne 0 -or -not (Test-Path (Join-Path $interrupted 'config/reader.confirmed'))) { throw 'Interrupted activation could not be retried' }
    if (Test-Path "$env:QA_EVENTS.pid") { Stop-Process -Id ([int](Get-Content "$env:QA_EVENTS.pid")) -Force -ErrorAction SilentlyContinue }
    Remove-Item -LiteralPath $env:QA_TASK -Force -ErrorAction SilentlyContinue
    $env:APPDATA = $previousAppData
    & (Get-Process -Id $PID).Path -NoProfile -File $fixture $modeFlag -Role node -InstallDir $install -PackageUrl $archive -NoBrowserUse -NoComputerUse -NoSecrets | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'Activation installer failed' }
    $config = Get-Content -LiteralPath (Join-Path $install 'node.env')
    if ($config -cnotcontains 'PUBLIC_ORIGIN=https://u-0123456789abcdef0123456789abcdef.t.became.bezrabotnyi.com' -or
        -not ($config -match '^BEZHANDS_MANAGED_READER_IDENTITY_DIR=')) { throw 'Verified Reader was not activated' }
    if ((Get-Content -LiteralPath $env:QA_EVENTS -ErrorAction SilentlyContinue) -cnotcontains 'confirmed') { throw 'Candidate did not acknowledge confirmation' }
    Write-Host 'PASS: installer activates the verified provisional Reader'
} finally {
    if ($env:QA_EVENTS -and (Test-Path "$env:QA_EVENTS.pid")) { Stop-Process -Id ([int](Get-Content "$env:QA_EVENTS.pid")) -Force -ErrorAction SilentlyContinue }
    Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
}
