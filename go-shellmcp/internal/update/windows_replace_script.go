package update

import "fmt"

func windowsReplaceScript(pid int, canonicalTask, helperTask, currentExe, stagedPath, scriptPath string, _ []string) string {
	return "$ErrorActionPreference='Stop';\n" +
		windowsOwnedTaskScript(canonicalTask, currentExe) +
		fmt.Sprintf(`
$current = %s
$staged = %s
$operationTag = [Guid]::NewGuid().ToString('N')
$candidate = $current + '.candidate-' + $operationTag
$backup = $current + '.previous-' + $operationTag
$rejected = $current + '.rejected-' + $operationTag
$ownerExecute = [string]$ownedAction.Execute
$ownerArguments = [string]$ownedAction.Arguments
function Get-OwnedInstallationTask {
    $task = Get-ScheduledTask -TaskName %s -TaskPath '\' -ErrorAction Stop
    $taskActions = @($task.Actions)
    if ($taskActions.Count -ne 1 -or [string]$taskActions[0].Execute -cne $ownerExecute -or [string]$taskActions[0].Arguments -cne $ownerArguments) {
        throw 'self-repair: installation task changed during update'
    }
    return $task
}
function Wait-InstallationProcess {
    $lastProcess = $null
    $hits = 0
    for ($i=0; $i -lt 80; $i++) {
        Start-Sleep -Milliseconds 250
        $running = @(Get-CimInstance Win32_Process -Filter "Name='shellmcp.exe'" -ErrorAction Stop | Where-Object { $_.ExecutablePath -and $_.ExecutablePath.Equals($current, [StringComparison]::OrdinalIgnoreCase) })
        if ($running.Count -ne 1) { $lastProcess=$null; $hits=0; continue }
        $procId = [int]$running[0].ProcessId
        if ($procId -eq $lastProcess) { $hits++ } else { $lastProcess=$procId; $hits=1 }
        if ($hits -ge 3) { return $true }
    }
    return $false
}
function Start-VerifiedInstallation {
    $t = Get-OwnedInstallationTask
    if ($t.State -ne 'Running') {
        try { Start-ScheduledTask -TaskName %s -TaskPath '\' -ErrorAction Stop } catch { }
    }
    if (Wait-InstallationProcess) { return $true }
    if (-not $launcherFallback) { return $false }
    $t = Get-OwnedInstallationTask
    if ($t.State -eq 'Running') { return $false }
    $fallback = Start-Process -FilePath $ownedAction.Execute -ArgumentList $ownedAction.Arguments -WindowStyle Hidden -ErrorAction Stop -PassThru
    if (Wait-InstallationProcess) { return $true }
    if (-not $fallback.HasExited) { $fallback.Kill(); $fallback.WaitForExit(3000) | Out-Null }
    return $false
}
try {
    Wait-Process -Id %d -Timeout 45 -ErrorAction SilentlyContinue
    for ($i=0; $i -lt 80; $i++) {
        $t = Get-OwnedInstallationTask
        if ($t.State -ne 'Running') { break }
        Start-Sleep -Milliseconds 250
    }
    if ($t.State -eq 'Running') { throw 'self-repair: old installation did not stop' }
    # The stage may live on a different drive. Copy only into an exclusive
    # sibling file, then exchange same-volume paths with the old bytes saved.
    $oldProcessVerifiedEmpty = $false
    try {
        $oldProcesses = @(Get-CimInstance Win32_Process -Filter "Name='shellmcp.exe'" -ErrorAction Stop | Where-Object { $_.ExecutablePath -and $_.ExecutablePath.Equals($current, [StringComparison]::OrdinalIgnoreCase) })
        if ($oldProcesses.Count -ne 0) { throw 'self-repair: old executable is still running' }
        $oldProcessVerifiedEmpty = $true
        [IO.File]::Copy($staged, $candidate, $false)
        for ($i=0; $i -lt 80; $i++) {
            try { [IO.File]::Replace($candidate, $current, $backup); break } catch {
                if ((Test-Path -LiteralPath $backup) -or $i -eq 79) { throw }
                Start-Sleep -Milliseconds 250
            }
        }
    } catch {
        if ($oldProcessVerifiedEmpty -and -not (Test-Path -LiteralPath $backup) -and (Test-Path -LiteralPath $current)) {
            if (-not (Start-VerifiedInstallation)) {
                throw 'self-repair: replacement was not applied and previous executable could not restart'
            }
        }
        throw
    }
    try {
        if (-not (Start-VerifiedInstallation)) {
            throw 'self-repair: updated installation did not restart'
        }
    } catch {
        # Revalidate ownership before stopping anything. If rollback cannot be
        # proven, leave the previous binary intact beside the installation.
        $t = Get-OwnedInstallationTask
        if ($t.State -eq 'Running') {
            Stop-ScheduledTask -TaskName %s -TaskPath '\' -ErrorAction Stop
        }
        for ($i=0; $i -lt 80; $i++) {
            try { [IO.File]::Replace($backup, $current, $rejected); break } catch {
                if ((Test-Path -LiteralPath $rejected) -or $i -eq 79) { throw }
                Start-Sleep -Milliseconds 250
            }
        }
        if (-not (Start-VerifiedInstallation)) {
            throw 'self-repair: previous executable restored but could not restart'
        }
        throw 'self-repair: new executable failed; previous executable restored and restarted'
    }
    Remove-Item -LiteralPath $backup -Force -ErrorAction SilentlyContinue
} finally {
    Remove-Item -LiteralPath $candidate,$rejected,$staged -Force -ErrorAction SilentlyContinue
    try { Unregister-ScheduledTask -TaskName %s -TaskPath '\' -Confirm:$false -ErrorAction SilentlyContinue } catch { }
    try { Remove-Item -LiteralPath %s -Force -ErrorAction SilentlyContinue } catch { }
}
`, powershellQuote(currentExe), powershellQuote(stagedPath),
			powershellQuote(canonicalTask), powershellQuote(canonicalTask), pid,
			powershellQuote(canonicalTask), powershellQuote(helperTask), powershellQuote(scriptPath))
}
