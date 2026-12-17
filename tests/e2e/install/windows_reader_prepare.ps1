#Requires -Version 7
param([Parameter(Mandatory=$true)][string]$IdentityHelper)
$ErrorActionPreference = 'Stop'
$root = Join-Path ([IO.Path]::GetTempPath()) ('reader-prep-test-' + [guid]::NewGuid().ToString('N'))
try {
    $env:APPDATA = Join-Path $root 'appdata'; $env:LOCALAPPDATA = Join-Path $root 'localappdata'
    $env:ProgramData = Join-Path $root 'programdata'; $env:COMPUTERNAME = 'synthetic'; $env:USERNAME = 'synthetic'
    $env:PUBLIC_ORIGIN = ''; $env:MCP_RESOURCE = ''; $env:GPTADMIN_NODE_PUBLIC_URL = ''
    $env:QA_READER_IDENTITY_HELPER = $IdentityHelper
    $env:HOOK_TEST_PATH = Join-Path $root 'user-path.txt'
    $source = Join-Path $root 'source'; $install = Join-Path $root 'install'
    New-Item -ItemType Directory -Force (Join-Path $source 'bin') | Out-Null
    $prior = Join-Path $root 'prior'; New-Item -ItemType Directory -Force $prior | Out-Null
    [IO.File]::WriteAllText($env:HOOK_TEST_PATH, $prior)
    Set-Content (Join-Path $source 'bin/gptadmin-node.exe') 'synthetic runtime'
    Set-Content (Join-Path $source 'bin/bezhook.exe') "Write-Output 'HOOK-MARKER'"
    Set-Content (Join-Path $source 'bin/gptadmin-reader-identity.exe') 'synthetic Windows helper'
    $archive = Join-Path $root 'full.zip'; Compress-Archive -Path (Join-Path $source '*') -DestinationPath $archive
    $original = [IO.File]::ReadAllText((Resolve-Path (Join-Path $PSScriptRoot '../../../deploy/install_win.ps1')))
    $adapted = $original.Replace('$IsAdmin = Test-Admin', '$IsAdmin = $false')
    $adapted = $adapted.Replace('& $ReaderIdentityHelper prepare $ReaderIdentityDir', '& $env:QA_READER_IDENTITY_HELPER prepare $ReaderIdentityDir')
    $adapted = $adapted.Replace("[Environment]::GetEnvironmentVariable('Path', 'User')", '(Get-Content -Raw -LiteralPath $env:HOOK_TEST_PATH)')
    $adapted = $adapted.Replace("[Environment]::SetEnvironmentVariable('Path', `$newPath, 'User')", '[IO.File]::WriteAllText($env:HOOK_TEST_PATH, $newPath)')
    $fixture = Join-Path $root 'installer.ps1'; [IO.File]::WriteAllText($fixture, $adapted)
    & (Get-Process -Id $PID).Path -NoProfile -File $fixture -User -Role node -InstallDir $install -PackageUrl $archive -NoStart -NoBrowserUse -NoComputerUse -NoSecrets | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'Synthetic bootstrap failed' }
    $key = Join-Path $install 'config/reader/reader.key'
    if (-not (Test-Path -LiteralPath $key -PathType Leaf)) { throw 'Fresh Full installer did not stage a Reader identity' }
    $label = & $IdentityHelper inspect (Split-Path $key)
    if ($LASTEXITCODE -ne 0 -or $label -notmatch '^u-[0-9a-f]{32}$') { throw 'Staged identity cannot be consumed' }
    $envFile = Get-Content -LiteralPath (Join-Path $install 'node.env')
    if ($envFile -match '^BEZHANDS_MANAGED_READER_IDENTITY_DIR=') { throw 'Reader was activated before issuer verification' }
    if ($envFile -notcontains 'PUBLIC_ORIGIN=http://127.0.0.1:9001') { throw 'Unverified public origin was installed' }
    $pathEntries = ([IO.File]::ReadAllText($env:HOOK_TEST_PATH)) -split ';'
    if ($pathEntries.Count -ne 2 -or $pathEntries[0] -cne $prior -or $pathEntries[1] -cne (Join-Path $install 'bin')) { throw 'Hook PATH was not preserved' }
    $resolve = @'
foreach ($dir in ((Get-Content -Raw -LiteralPath $env:HOOK_TEST_PATH) -split ';')) {
    $command = Join-Path $dir 'bezhook.exe'
    if (Test-Path -LiteralPath $command -PathType Leaf) { & (Get-Process -Id $PID).Path -NoProfile -File $command; exit $LASTEXITCODE }
}
exit 3
'@
    if ((& (Get-Process -Id $PID).Path -NoProfile -Command $resolve) -ne 'HOOK-MARKER') { throw 'Fresh terminal did not resolve packaged Hook' }
    $before = [IO.File]::ReadAllBytes($key)
    & (Get-Process -Id $PID).Path -NoProfile -File $fixture -User -Role node -InstallDir $install -PackageUrl $archive -NoStart -NoBrowserUse -NoComputerUse -NoSecrets | Out-Null
    if ($LASTEXITCODE -ne 0 -or -not [Linq.Enumerable]::SequenceEqual([byte[]]$before, [byte[]][IO.File]::ReadAllBytes($key))) { throw 'Rerun changed Reader identity' }
    Remove-Item -LiteralPath (Join-Path $install 'node.env')
    & (Get-Process -Id $PID).Path -NoProfile -File $fixture -User -Role node -InstallDir $install -PackageUrl $archive -NoStart -NoBrowserUse -NoComputerUse -NoSecrets | Out-Null
    if ($LASTEXITCODE -ne 0 -or -not [Linq.Enumerable]::SequenceEqual([byte[]]$before, [byte[]][IO.File]::ReadAllBytes($key))) { throw 'Interrupted preparation failed to reuse identity' }
    Remove-Item -LiteralPath (Join-Path $install 'node.env')
    [IO.File]::WriteAllText($key, 'invalid')
    & (Get-Process -Id $PID).Path -NoProfile -File $fixture -User -Role node -InstallDir $install -PackageUrl $archive -NoStart -NoBrowserUse -NoComputerUse -NoSecrets 2>$null | Out-Null
    if ($LASTEXITCODE -eq 0 -or [IO.File]::ReadAllText($key) -cne 'invalid' -or (Test-Path -LiteralPath (Join-Path $install 'node.env'))) { throw 'Corrupt staged identity was accepted or replaced' }
    $env:PUBLIC_ORIGIN = 'https://manual.example.invalid'; $env:MCP_RESOURCE = $env:PUBLIC_ORIGIN; $env:GPTADMIN_NODE_PUBLIC_URL = $env:PUBLIC_ORIGIN
    $manual = Join-Path $root 'manual'; $env:APPDATA = Join-Path $root 'manual-appdata'
    & (Get-Process -Id $PID).Path -NoProfile -File $fixture -User -Role node -InstallDir $manual -PackageUrl $archive -NoStart -NoBrowserUse -NoComputerUse -NoSecrets | Out-Null
    if ($LASTEXITCODE -ne 0 -or (Test-Path -LiteralPath (Join-Path $manual 'config/reader'))) { throw 'Manual installation was enrolled' }
    $manualConfig = Get-Content -LiteralPath (Join-Path $manual 'node.env')
    foreach ($name in @('PUBLIC_ORIGIN','MCP_RESOURCE','GPTADMIN_NODE_PUBLIC_URL')) { if ($manualConfig -cnotcontains "$name=https://manual.example.invalid") { throw "Manual origin not preserved: $name" } }
    $env:PUBLIC_ORIGIN = ''; $env:MCP_RESOURCE = ''; $env:GPTADMIN_NODE_PUBLIC_URL = ''
    $clientSource = Join-Path $root 'client-source'; New-Item -ItemType Directory -Force (Join-Path $clientSource 'bin') | Out-Null
    Set-Content (Join-Path $clientSource 'bin/shellmcp.exe') 'synthetic client'
    Set-Content (Join-Path $clientSource 'bin/gptadmin-reader-identity.exe') 'synthetic Windows helper'
    $clientZip = Join-Path $root 'client.zip'; Compress-Archive -Path (Join-Path $clientSource '*') -DestinationPath $clientZip
    $client = Join-Path $root 'client'; $env:APPDATA = Join-Path $root 'client-appdata'
    & (Get-Process -Id $PID).Path -NoProfile -File $fixture -User -Role executor -HubUrl 'https://manager.example.invalid' -InstallDir $client -PackageUrl $clientZip -NoStart -NoBrowserUse -NoComputerUse -NoSecrets | Out-Null
    if ($LASTEXITCODE -ne 0 -or (Test-Path -LiteralPath (Join-Path $client 'config/reader'))) { throw 'Client-only installation was enrolled' }
    Remove-Item -LiteralPath (Join-Path $source 'bin/gptadmin-reader-identity.exe')
    $legacyZip = Join-Path $root 'legacy.zip'; Compress-Archive -Path (Join-Path $source '*') -DestinationPath $legacyZip
    $legacy = Join-Path $root 'legacy'; $env:APPDATA = Join-Path $root 'legacy-appdata'
    & (Get-Process -Id $PID).Path -NoProfile -File $fixture -User -Role node -InstallDir $legacy -PackageUrl $legacyZip -NoStart -NoBrowserUse -NoComputerUse -NoSecrets | Out-Null
    if ($LASTEXITCODE -ne 0 -or (Test-Path -LiteralPath (Join-Path $legacy 'config/reader'))) { throw 'Legacy package was changed or enrolled' }
    Write-Host 'PASS: fresh Full stages Reader identity and exposes Hook without claiming Reader activation; rerun, manual, client, legacy and corrupt state verified'
} finally { Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue }
