# The Windows packager prepends the bootstrap's release, launcher and service helpers.
function Start-MaintainedRuntime {
    if ($UserMode) {
        Start-Process -FilePath (Join-Path $PSHOME 'powershell.exe') -WindowStyle Hidden -ArgumentList @(
            '-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', (Quote-Argument $RunScript))
    } else {
        Start-ScheduledTask -TaskName $TaskName -TaskPath '\' -ErrorAction Stop
    }
    if ($LocalHub -and !(Wait-HubHealth)) { throw 'Центр управления не отвечает после запуска.' }
    $deadline = [DateTime]::UtcNow.AddSeconds(30)
    while (!@(Get-OwnedProcess $runtimeName $CurrentExe).Count -and [DateTime]::UtcNow -lt $deadline) {
        Start-Sleep -Milliseconds 250
    }
    Start-Sleep -Seconds 3
    if (!@(Get-OwnedProcess $runtimeName $CurrentExe).Count) { throw 'Программа не запустилась.' }
}

function Stop-MaintainedRuntime {
    if (!$UserMode -and (Get-ScheduledTask -TaskName $TaskName -TaskPath '\' -ErrorAction SilentlyContinue)) {
        Stop-ScheduledTask -TaskName $TaskName -TaskPath '\' -ErrorAction Stop
    }
    Stop-OwnedRuntime $runtimeName $CurrentExe
}

function Invoke-Maintenance([hashtable]$Installation, [string]$Mode) {
    $InstallDir = $Installation.install_dir
    $LocalHub = $Installation.role -eq 'node'
    $UserMode = $Installation.scope -eq 'user'
    $IsSystemPrincipal = Test-SystemPrincipal
    $HubUrl = $Installation.hub_url
    $runtimeBase = if ($LocalHub) { 'node' } else { 'shellmcp' }
    $runtimeName = if ($LocalHub) { 'gptadmin-node' } else { 'shellmcp' }
    $edition = if ($LocalHub) { 'full' } else { 'client' }
    $BinDir = Join-Path $InstallDir 'bin'
    $CurrentExe = Join-Path $BinDir "$runtimeName.exe"
    $RunScript = Join-Path $InstallDir "run_$runtimeBase.ps1"
    $BatchScript = Join-Path $InstallDir "run_$runtimeBase.cmd"
    $saved = Read-Values (Join-Path $InstallDir "$runtimeBase.env")
    if (!$saved.Count) { throw 'Старая раздельная установка требует переноса в единый узел.' }
    if (Test-Path -LiteralPath (Join-Path $InstallDir 'config\reader.pending')) {
        throw 'Сначала завершите настройку адреса этой установки.'
    }
    Assert-Reader
    $TaskName = $saved.SHELLMCP_SERVICE_NAME
    $defaultName = "gptadmin-$runtimeBase"
    if (!$TaskName) { $TaskName = $defaultName }
    if ($TaskName -match '[\\/:*?"<>|\[\]\x00-\x1f]' -or $TaskName -in @('.', '..')) { throw 'Недопустимое имя службы.' }
    $startupName = if ($TaskName -eq "$defaultName-$env:USERNAME") { $defaultName } else { $TaskName }
    $StartupScript = Join-Path ([Environment]::GetFolderPath('Startup')) "$startupName.cmd"
    $temp = Join-Path ([IO.Path]::GetTempPath()) ('bezhands-' + [guid]::NewGuid().ToString('N'))
    $package = Join-Path $temp 'package'
    $archive = Join-Path $temp 'release.zip'
    $keep = $false
    $lock = [IO.File]::Open((Join-Path $InstallDir '.installer.lock'), 'OpenOrCreate', 'ReadWrite', 'None')
    try {
        New-Item -ItemType Directory -Path $temp | Out-Null
        $expected = Resolve-WindowsReleasePackage $edition (Get-WindowsPackageArch)
        if ($expected.Offline) { Copy-Item -LiteralPath $expected.Url -Destination $archive }
        else { Invoke-WebRequest -UseBasicParsing -Uri $expected.Url -OutFile $archive }
        Assert-WindowsPackage $archive $expected
        Expand-Archive -LiteralPath $archive -DestinationPath $package
        $names = if ($LocalHub) { @('gptadmin-node.exe') } else { @('shellmcp.exe','shellmcp_win.exe') }
        $exe = Get-ChildItem -LiteralPath $package -Recurse -File | Where-Object { $_.Name -in $names } | Select-Object -First 1
        if (!$exe) { throw 'В проверенном пакете нет исполняемого файла.' }
        if ((Get-Installation $InstallDir).fingerprint -ne $Installation.fingerprint) { throw 'Настройки изменились. Откройте мастер заново.' }
        $wasRunning = @(Get-OwnedProcess $runtimeName $CurrentExe).Count -gt 0
        $taskXml = $null
        if (!$UserMode) {
            $task = Get-ScheduledTask -TaskName $TaskName -TaskPath '\' -ErrorAction SilentlyContinue
            if ($task) {
                if (!([string]$task.Actions.Arguments).Contains(('"{0}"' -f $RunScript))) { throw 'Служба принадлежит другой установке.' }
                $taskXml = Export-ScheduledTask -TaskName $TaskName -TaskPath '\'
            }
        } elseif ((Test-Path -LiteralPath $StartupScript) -and !([IO.File]::ReadAllText($StartupScript)).Contains($BatchScript)) {
            throw 'Автозапуск принадлежит другой установке.'
        }
        $repair = $Mode -eq 'reinstall' -or !(Test-Path -LiteralPath $RunScript) -or !(Test-Path -LiteralPath $BatchScript) -or
            ($UserMode -and !(Test-Path -LiteralPath $StartupScript)) -or (!$UserMode -and !$taskXml)
        if (!$repair -and $wasRunning -and
            (Get-FileHash -LiteralPath $CurrentExe).Hash -eq (Get-FileHash -LiteralPath $exe.FullName).Hash -and
            (!$LocalHub -or (Wait-HubHealth))) {
            Write-Output 'The installed runtime is current.'
            Complete-Installation
            return
        }
        $payload = [ordered]@{ $CurrentExe = $exe.FullName }
        if ($LocalHub) {
            foreach ($name in @('admin','openapi.yaml','custom-gpt-instructions.md')) {
                $item = Get-ChildItem -LiteralPath $package -Filter $name -Recurse | Select-Object -First 1
                if (!$item) { continue }
                $target = Join-Path $InstallDir "public\$name"
                if ($item.PSIsContainer) {
                    foreach ($file in Get-ChildItem -LiteralPath $item.FullName -File -Recurse -Force) {
                        $relative = $file.FullName.Substring($item.FullName.Length + 1)
                        $payload[(Join-Path $target $relative)] = $file.FullName
                    }
                } else { $payload[$target] = $item.FullName }
            }
        }
        $paths = @($payload.Keys)
        $receiptPath = Join-Path $InstallDir 'setup\install-result.json'
        $paths += $receiptPath
        if ($repair) {
            $paths += @($RunScript, $BatchScript)
            if ($UserMode) { $paths += $StartupScript }
        }
        $hook = $LocalHub -and (Test-Path -LiteralPath (Join-Path $package 'bin\bezhook.exe'))
        if ($hook) { $paths += @((Join-Path $BinDir 'bezhook.exe'), (Join-Path $BinDir '.bezhook.sha256')) }
        # Only replace program files. Configuration, identity, credentials and live databases stay in place.
        $backups = @{}
        foreach ($path in $paths) {
            if (Test-Path -LiteralPath $path) {
                if (!(Test-Path -LiteralPath $path -PathType Leaf)) { throw "Ожидался файл: $path" }
                $backups[$path] = Join-Path $temp ([guid]::NewGuid().ToString('N'))
                Copy-Item -LiteralPath $path -Destination $backups[$path] -Force
            }
        }
        $changed = @()
        $taskChanged = $false
        try {
            Stop-MaintainedRuntime
            foreach ($path in $payload.Keys) {
                $changed += $path
                [IO.Directory]::CreateDirectory([IO.Path]::GetDirectoryName($path)) | Out-Null
                [IO.File]::Copy($payload[$path], $path, $true)
            }
            if ($hook) {
                $changed += @((Join-Path $BinDir 'bezhook.exe'), (Join-Path $BinDir '.bezhook.sha256'))
                Install-PackagedBezHook $package $BinDir | Out-Null
            }
            if ($repair) {
                $changed += @($RunScript, $BatchScript)
                Restore-Launchers
                if ($UserMode) { $changed += $StartupScript }
                Install-Task -Name $TaskName -Run $RunScript -Batch $BatchScript -Startup $StartupScript | Out-Null
                $taskChanged = !$UserMode
            }
            Start-MaintainedRuntime
            if ((Get-Installation $InstallDir).fingerprint -ne $Installation.fingerprint) { throw 'Настройки изменились во время установки.' }
            $changed += $receiptPath
            Complete-Installation
        } catch {
            $failure = $_.Exception.Message
            try {
                Stop-MaintainedRuntime
                foreach ($path in $changed) {
                    if ($backups.ContainsKey($path)) {
                        if ((Test-Path -LiteralPath $path) -and
                            (Get-FileHash -LiteralPath $path).Hash -eq (Get-FileHash -LiteralPath $backups[$path]).Hash) { continue }
                        [IO.File]::Copy($backups[$path], $path, $true)
                    } else { [IO.File]::Delete($path) }
                }
                if ($taskChanged) {
                    if ($taskXml) { Register-ScheduledTask -TaskName $TaskName -Xml $taskXml -Force | Out-Null }
                    else { Unregister-ScheduledTask -TaskName $TaskName -TaskPath '\' -Confirm:$false }
                }
                if ($wasRunning) { Start-MaintainedRuntime }
            } catch {
                $keep = $true
                throw "$failure Откат не завершён: $($_.Exception.Message) Копии: $temp"
            }
            throw "$failure Предыдущая установка восстановлена."
        }
    } finally {
        $lock.Dispose()
        if (!$keep) { Remove-Item -LiteralPath $temp -Recurse -Force -ErrorAction SilentlyContinue }
    }
}
