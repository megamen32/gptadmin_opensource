#Requires -Version 7
$ErrorActionPreference = 'Stop'
$root = Join-Path ([IO.Path]::GetTempPath()) ('reader-origin-test-' + [guid]::NewGuid().ToString('N'))
try {
    $env:APPDATA = Join-Path $root 'appdata'
    $env:LOCALAPPDATA = Join-Path $root 'localappdata'
    $env:ProgramData = Join-Path $root 'programdata'
    $env:COMPUTERNAME = 'synthetic'; $env:USERNAME = 'synthetic'
    $source = Join-Path $root 'source'; $install = Join-Path $root 'install'
    New-Item -ItemType Directory -Force (Join-Path $source 'bin'), $install | Out-Null
    Set-Content (Join-Path $source 'bin/gptadmin-node.exe') 'synthetic runtime'
    $archive = Join-Path $root 'full.zip'
    Compress-Archive -Path (Join-Path $source '*') -DestinationPath $archive
    $envFile = Join-Path $install 'node.env'
    @('PUBLIC_ORIGIN=https://existing.example.invalid', 'MCP_RESOURCE=https://existing.example.invalid', 'GPTADMIN_NODE_PUBLIC_URL=https://existing.example.invalid') | Set-Content $envFile
    $original = [IO.File]::ReadAllText((Resolve-Path (Join-Path $PSScriptRoot '../../../deploy/install_win.ps1')))
    $adapted = $original.Replace('$IsAdmin = Test-Admin', '$IsAdmin = $false')
    $fixture = Join-Path $root 'installer.ps1'; [IO.File]::WriteAllText($fixture, $adapted)
    & (Get-Process -Id $PID).Path -NoProfile -File $fixture -User -Role node -InstallDir $install -PackageUrl $archive -NoStart -NoBrowserUse -NoComputerUse -NoSecrets | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'Synthetic bootstrap failed' }
    $result = Get-Content -LiteralPath $envFile
    foreach ($expected in @('PUBLIC_ORIGIN=https://existing.example.invalid', 'MCP_RESOURCE=https://existing.example.invalid', 'GPTADMIN_NODE_PUBLIC_URL=https://existing.example.invalid')) {
        if ($result -cnotcontains $expected) { throw "Bootstrap changed existing origin: $($expected.Split('=')[0])" }
    }
    Write-Host 'PASS: full bootstrap preserves existing custom origins'
} finally { Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue }
