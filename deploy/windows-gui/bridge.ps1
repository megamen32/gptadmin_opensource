#Requires -Version 5.1
param(
    [ValidateSet('inspect', 'validate', 'install', 'uninstall')][string]$Action,
    [Parameter(Mandatory = $true)][string]$RequestFile,
    [Parameter(Mandatory = $true)][string]$ResultFile
)

# This is a UI adapter. Runtime installation, identity, updates and startup remain
# owned by deploy/install_win.ps1. No user input is evaluated as PowerShell code.
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Console]::OutputEncoding = [Text.Encoding]::Default
$script:Result = @{}

function Read-Values([string]$Path) {
    $values = @{}
    if (Test-Path -LiteralPath $Path -PathType Leaf) {
        foreach ($line in [IO.File]::ReadAllLines($Path)) {
            $parts = $line -split '=', 2
            if ($parts.Length -eq 2 -and $parts[0] -notmatch '^\s*[;#]') {
                $values[$parts[0].Trim()] = $parts[1]
            }
        }
    }
    return $values
}

function Write-Result([hashtable]$Values) {
    $lines = @('[result]')
    foreach ($key in ($Values.Keys | Sort-Object)) {
        $value = ([string]$Values[$key]) -replace '[\r\n\x00]', ' '
        $lines += "$key=$value"
    }
    [IO.File]::WriteAllLines($ResultFile, $lines, [Text.Encoding]::Unicode)
}

function Get-Installation([string]$Directory) {
    $node = Read-Values (Join-Path $Directory 'node.env')
    $legacy = Read-Values (Join-Path $Directory 'hub.env')
    $agent = Read-Values (Join-Path $Directory 'shellmcp.env')
    $role = if ($node.Count -or $legacy.Count) { 'node' } elseif ($agent.Count) { 'executor' } else { '' }
    $settings = if ($node.Count) { $node } elseif ($legacy.Count) { $legacy } else { $agent }
    $scope = $settings.SHELLMCP_SERVICE_SCOPE
    if (-not $scope) { $scope = $agent.SHELLMCP_SERVICE_SCOPE }
    if (-not $scope) {
        $userRoot = [IO.Path]::GetFullPath((Join-Path $env:LOCALAPPDATA 'gptadmin')).TrimEnd('\')
        $scope = if ($Directory.Equals($userRoot, [StringComparison]::OrdinalIgnoreCase)) { 'user' } else { 'system' }
    }
    $hash = [Security.Cryptography.SHA256]::Create()
    try {
        $parts = foreach ($name in @('node.env', 'hub.env', 'shellmcp.env')) {
            $path = Join-Path $Directory $name
            if (Test-Path -LiteralPath $path -PathType Leaf) {
                $name + ':' + [Convert]::ToBase64String($hash.ComputeHash([IO.File]::ReadAllBytes($path)))
            } else { $name + ':absent' }
        }
        $fingerprint = [Convert]::ToBase64String($hash.ComputeHash([Text.Encoding]::UTF8.GetBytes(($parts -join '|'))))
        $id = ([BitConverter]::ToString($hash.ComputeHash([Text.Encoding]::UTF8.GetBytes($Directory.ToLowerInvariant())))).Replace('-', '').Substring(0, 12).ToLowerInvariant()
    } finally { $hash.Dispose() }
    $hub = if ($role -eq 'node') {
        $port = if ($settings.GPTADMIN_HUB_PORT) { $settings.GPTADMIN_HUB_PORT } else { '9001' }
        "http://127.0.0.1:$port"
    } else { [string]$agent.HUB_URL }
    return @{ role=$role; hub_url=$hub; scope=$scope; fingerprint=$fingerprint; install_id=$id; install_dir=$Directory; name=$agent.SHELLMCP_NAME }
}

function Assert-HubUrl([string]$Value) {
    $uri = $null
    if (-not [Uri]::TryCreate($Value, [UriKind]::Absolute, [ref]$uri) -or
        $uri.Scheme -notin @('https', 'http') -or -not $uri.Host -or
        $uri.UserInfo -or $uri.Query -or $uri.Fragment -or $Value -match '[\s"\x00-\x1f]') {
        throw 'Введите полный адрес центра управления, например https://admin.example.com, без пароля и параметров.'
    }
    return $uri.AbsoluteUri.TrimEnd('/')
}

function Quote-Argument([string]$Value) {
    if ($Value -match '["\r\n\x00]') { throw 'Недопустимый символ в параметрах установки.' }
    # Quote for CreateProcess / CommandLineToArgvW, including trailing slashes.
    return '"' + ($Value -replace '(\\+)$', '$1$1') + '"'
}

function Invoke-NativeInstaller([hashtable]$Arguments) {
    $bootstrap = Join-Path $PSScriptRoot 'install_win.ps1'
    if (-not (Test-Path -LiteralPath $bootstrap -PathType Leaf)) { throw 'В установщике отсутствует install_win.ps1.' }
    $argv = @('-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', $bootstrap)
    foreach ($key in ($Arguments.Keys | Sort-Object)) {
        $argv += '-' + $key
        if ($Arguments[$key] -isnot [bool]) { $argv += [string]$Arguments[$key] }
    }
    $start = [Diagnostics.ProcessStartInfo]::new()
    $start.FileName = Join-Path $PSHOME 'powershell.exe'
    $start.Arguments = ($argv | ForEach-Object { Quote-Argument $_ }) -join ' '
    $start.UseShellExecute = $false
    $start.CreateNoWindow = $true
    $start.RedirectStandardOutput = $true
    $start.RedirectStandardError = $true
    # The GUI's explicit choice and existing installation, never ambient values,
    # decide the target. Credentials are restored by the native installer.
    foreach ($key in @('GPTADMIN_INSTALL_ROLE','PACKAGE_URL','GPTADMIN_DIR','HUB_URL',
        'SHELLMCP_TOKEN','CTL_TOKEN','ADMIN_PASSWORD','OAUTH_CLIENT_SECRET','GPTADMIN_HUB_PORT',
        'SHELLMCP_PORT','SHELLMCP_BIND','SHELLMCP_NAME','SHELLMCP_URL','SHELLMCP_TRANSPORT',
        'HUB_PUBLIC_KEY','SHELLMCP_TASK_NAME')) { $start.EnvironmentVariables.Remove($key) }
    $process = [Diagnostics.Process]::new()
    $process.StartInfo = $start
    try {
        if (-not $process.Start()) { throw 'Не удалось запустить установку.' }
        $stderr = $process.StandardError.ReadToEndAsync()
        while (-not $process.StandardOutput.EndOfStream) {
            $line = $process.StandardOutput.ReadLine()
            if ($line -match '(?i)(password|token|secret)\s*[:=]') { continue }
            if ($line) { Write-Output $line }
        }
        $process.WaitForExit()
        $errorText = $stderr.GetAwaiter().GetResult()
        if ($process.ExitCode -ne 0) {
            $safe = ($errorText -split '\r?\n' | Where-Object { $_ -and $_ -notmatch '(?i)(password|token|secret)\s*[:=]' } | Select-Object -First 4) -join ' '
            if (-not $safe) { $safe = 'Проверьте подключение к интернету и повторите установку.' }
            throw "Установка не завершена (код $($process.ExitCode)). $safe"
        }
    } finally { $process.Dispose() }
}

function Complete-Installation {
    $after = Get-Installation $directory
    if ($after.role -ne $role) { throw 'Не удалось подтвердить выбранный режим установки.' }
    $result = @{} + $after
    $result.status = 'installed'
    $result.admin_url = $after.hub_url.TrimEnd('/') + '/admin'
    $result.maintenance = $maintenance
    $result.message = if ($maintenance -eq 'reinstall') {
        'Bez Hands переустановлен. Настройки, данные и подключение сохранены.'
    } elseif ($role -eq 'node') {
        if ($installed.role) {
            'Bez Hands обновлён. Откройте панель управления. Настройки, данные и учётные данные сохранены.'
        } else {
            'Bez Hands установлен. Откройте панель управления. Данные для входа сохранены на этом компьютере.'
        }
    } elseif ($installed.role) {
        'Bez Hands обновлён. Настройки подключения сохранены. Статус компьютера можно посмотреть в центре управления.'
    } else {
        "Bez Hands установлен. Подтвердите компьютер «$($after.name)» в вашем центре управления. До подтверждения удалённый доступ не включён."
    }
    $setupDir = Join-Path $directory 'setup'
    New-Item -ItemType Directory -Force -Path $setupDir | Out-Null
    $receipt = @{status='installed';role=$after.role;hub_url=$after.hub_url;scope=$after.scope;install_id=$after.install_id;installed_at=[DateTime]::UtcNow.ToString('o')}
    [IO.File]::WriteAllText((Join-Path $setupDir 'install-result.json'), ($receipt | ConvertTo-Json), [Text.UTF8Encoding]::new($false))
    Write-Result $result
}

try {
    $request = Read-Values $RequestFile
    $directory = $request.install_dir
    if (-not $directory -or -not [IO.Path]::IsPathRooted($directory)) { throw 'Не задан каталог установки.' }
    $directory = [IO.Path]::GetFullPath($directory).TrimEnd('\')
    if ($directory -eq [IO.Path]::GetPathRoot($directory).TrimEnd('\')) { throw 'Корень диска нельзя использовать как каталог установки.' }
    if ($directory -match '["\r\n\x00]') { throw 'Недопустимый каталог установки.' }
    $installed = Get-Installation $directory
    if ($Action -eq 'inspect') {
        $result = @{} + $installed
        $result.status = 'ok'
        Write-Result $result
        exit 0
    }
    if ($Action -ne 'uninstall' -and $request.fingerprint -ne $installed.fingerprint) {
        throw 'Настройки программы изменились. Закройте и заново откройте установщик.'
    }
    $maintenance = [string]$request.maintenance
    if ($installed.role -and !$maintenance) { $maintenance = 'update' }
    if ($maintenance -and (!$installed.role -or $maintenance -notin @('update','reinstall'))) {
        throw 'Выберите обновление или переустановку существующей копии.'
    }
    $role = [string]$request.role
    if ($Action -eq 'uninstall') { $role = $installed.role }
    if ($role -notin @('node', 'executor')) { throw 'Выберите, как вы хотите использовать Bez Hands.' }
    if ($installed.role -and $role -ne $installed.role) { throw 'Установленная копия использует другой режим. Обновление должно сохранить её назначение.' }
    $hub = ''
    if ($role -eq 'executor') {
        $hub = Assert-HubUrl ([string]$request.hub_url)
        if ($installed.role -and $hub -ne $installed.hub_url.TrimEnd('/')) {
            throw 'Обновление сохраняет существующий центр управления. Измените подключение отдельно в настройках.'
        }
    }
    $arguments = @{ InstallDir=$directory; Role=$role }
    if (-not $installed.role) {
        if ($request.browser_use -eq '0') { $arguments.NoBrowserUse = $true }
        if ($request.computer_use -eq '0') { $arguments.NoComputerUse = $true }
        if ($request.secrets -eq '0') { $arguments.NoSecrets = $true }
    }
    if ($installed.scope -eq 'user') { $arguments.User = $true } else { $arguments.System = $true }
    if ($hub) { $arguments.HubUrl = $hub }
    foreach ($entry in @(@('hub_port','HubPort'), @('shell_port','ShellmcpPort'))) {
        if ($request[$entry[0]]) {
            $port = 0
            if (-not [int]::TryParse($request[$entry[0]], [ref]$port) -or $port -lt 1 -or $port -gt 65535) { throw 'Неверный номер порта.' }
            $arguments[$entry[1]] = $port
        }
    }
    if ($request.name) {
        if ($request.name -match '[\r\n\x00]' -or $request.name.Length -gt 180) { throw 'Неверное имя компьютера.' }
        $arguments.ShellmcpName = $request.name
    }
    $defaultSystem = [IO.Path]::GetFullPath((Join-Path $env:ProgramData 'gptadmin')).TrimEnd('\')
    $defaultUser = [IO.Path]::GetFullPath((Join-Path $env:LOCALAPPDATA 'gptadmin')).TrimEnd('\')
    if (-not $installed.role -and $directory -ne $defaultSystem -and $directory -ne $defaultUser) {
        $arguments.TaskName = 'gptadmin-setup-' + $installed.install_id
    }
    if ($Action -eq 'validate') { Write-Result @{status='ok'}; exit 0 }
    if ($Action -eq 'uninstall') {
        $arguments.Uninstall = $true
        Write-Output 'Stopping the owned program and removing startup...'
        Invoke-NativeInstaller $arguments
        $runtime = if ($role -eq 'node') { 'gptadmin-node' } else { 'shellmcp' }
        $base = if ($role -eq 'node') { 'node' } else { 'shellmcp' }
        foreach ($relative in @("bin\$runtime.exe", "bin\$runtime.exe.bak", "run_$base.ps1", "run_$base.cmd")) {
            $path = Join-Path $directory $relative
            if (Test-Path -LiteralPath $path -PathType Leaf) { Remove-Item -LiteralPath $path -Force }
        }
        Write-Result @{status='removed';message='Программа удалена. Настройки и данные сохранены.'}
        exit 0
    }
    if ($role -eq 'executor') {
        Write-Output 'Checking the management center...'
        try { $response = Invoke-WebRequest -UseBasicParsing -TimeoutSec 15 -Uri ($hub + '/healthz') }
        catch { throw 'Центр управления недоступен. Проверьте его адрес и подключение к интернету.' }
        if ($response.StatusCode -ne 200) { throw 'Центр управления пока не готов принимать подключения.' }
    }
    Write-Output 'Downloading the verified release and configuring startup...'
    if ($maintenance) {
        . (Join-Path $PSScriptRoot 'maintenance.ps1')
        Invoke-Maintenance $installed $maintenance
    } else {
        Invoke-NativeInstaller $arguments
        Complete-Installation
    }
} catch {
    $message = $_.Exception.Message
    Write-Result @{status='error';message=$message}
    Write-Output 'Installation failed. See the error in the setup window.'
    exit 2
}
