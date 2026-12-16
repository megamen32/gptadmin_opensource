#Requires -Version 7
param([Parameter(Mandatory=$true)][string]$Baseline)
$ErrorActionPreference = 'Stop'
$root = Join-Path ([IO.Path]::GetTempPath()) ('bezhook-test-' + [guid]::NewGuid().ToString('N'))
$candidate = (Resolve-Path (Join-Path $PSScriptRoot '../../../deploy/install_win.ps1')).Path
$env:APPDATA = Join-Path $root 'appdata'
$env:LOCALAPPDATA = Join-Path $root 'localappdata'
$env:ProgramData = Join-Path $root 'programdata'
$env:COMPUTERNAME = 'synthetic'
$env:USERNAME = 'synthetic'
$env:HOOK_TEST_PATH = Join-Path $root 'user-path.txt'
try {
    New-Item -ItemType Directory -Force $root | Out-Null
    $source = Join-Path $root 'source'; New-Item -ItemType Directory -Force (Join-Path $source 'bin') | Out-Null
    Set-Content (Join-Path $source 'bin/gptadmin-node.exe') 'synthetic runtime'
    Set-Content (Join-Path $source 'bin/bezhook.exe') "Write-Output 'HOOK-MARKER'"
    $archive = Join-Path $root 'full.zip'; Compress-Archive -Path (Join-Path $source '*') -DestinationPath $archive
    Remove-Item (Join-Path $source 'bin/bezhook.exe')
    $oldArchive = Join-Path $root 'old.zip'; Compress-Archive -Path (Join-Path $source '*') -DestinationPath $oldArchive
    function Fixture([string]$inputFile, [string]$outputFile) {
        $s = [IO.File]::ReadAllText($inputFile)
        $s = $s.Replace('$IsAdmin = Test-Admin', '$IsAdmin = $false')
        $s = $s.Replace("[Environment]::GetEnvironmentVariable('Path', 'User')", '(Get-Content -Raw -LiteralPath $env:HOOK_TEST_PATH)')
        $s = $s.Replace("[Environment]::SetEnvironmentVariable('Path', `$newPath, 'User')", '[IO.File]::WriteAllText($env:HOOK_TEST_PATH, $newPath)')
        [IO.File]::WriteAllText($outputFile, $s)
    }
    $old = Join-Path $root 'old.ps1'; $new = Join-Path $root 'new.ps1'
    Fixture $Baseline $old; Fixture $candidate $new
    $pwsh = (Get-Process -Id $PID).Path
    function Install([string]$script, [string]$dir, [string]$zip) {
        $env:APPDATA = Join-Path $dir 'appdata'
        & $pwsh -NoProfile -File $script -User -Role node -InstallDir $dir -PackageUrl $zip -NoStart -NoComputerUse -NoBrowserUse -NoSecrets | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "Bootstrap failed: $script" }
    }
    function Resolve-Marker {
        $child = @'
$paths = (Get-Content -Raw -LiteralPath $env:HOOK_TEST_PATH) -split ';'
foreach ($dir in $paths) {
    $cmd = Join-Path $dir 'bezhook.exe'
    if (Test-Path -LiteralPath $cmd -PathType Leaf) { & (Get-Process -Id $PID).Path -NoProfile -File $cmd; exit $LASTEXITCODE }
}
exit 3
'@
        & $pwsh -NoProfile -Command $child
    }
    $foreign = Join-Path $root 'foreign'; New-Item -ItemType Directory $foreign | Out-Null
    [IO.File]::WriteAllText($env:HOOK_TEST_PATH, $foreign)
    Install $old (Join-Path $root 'old-install') $archive
    $null = Resolve-Marker
    if ($LASTEXITCODE -ne 3) { throw 'Baseline unexpectedly exposes the packaged command' }
    Write-Host 'RED: previous full bootstrap completed but fresh simulated terminal could not resolve BezHook'
    $dir = Join-Path $root 'new-install'
    Install $new $dir $archive
    if ((Resolve-Marker) -ne 'HOOK-MARKER') { throw 'Fresh terminal failed to resolve packaged command' }
    $path1 = [IO.File]::ReadAllText($env:HOOK_TEST_PATH)
    Install $new $dir $archive
    if ([IO.File]::ReadAllText($env:HOOK_TEST_PATH) -cne $path1 -or (Resolve-Marker) -ne 'HOOK-MARKER') { throw 'Rerun changed PATH or lost command' }
    Set-Content (Join-Path $foreign 'bezhook.exe') "Write-Output 'FOREIGN-MARKER'"
    Install $new $dir $archive
    if ((Resolve-Marker) -ne 'FOREIGN-MARKER') { throw 'Foreign command precedence changed' }
    if ((Get-Content -Raw (Join-Path $foreign 'bezhook.exe')) -notmatch 'FOREIGN-MARKER') { throw 'Foreign command overwritten' }
    $occupied = Join-Path $root 'occupied'; New-Item -ItemType Directory -Force (Join-Path $occupied 'bin') | Out-Null
    Set-Content (Join-Path $occupied 'bin/bezhook.exe') "Write-Output 'OCCUPIED-MARKER'"
    $env:APPDATA = Join-Path $occupied 'appdata'
    & $pwsh -NoProfile -File $new -User -Role node -InstallDir $occupied -PackageUrl $archive -NoStart -NoComputerUse -NoBrowserUse -NoSecrets 2>$null | Out-Null
    if ($LASTEXITCODE -eq 0 -or (Get-Content -Raw (Join-Path $occupied 'bin/bezhook.exe')) -notmatch 'OCCUPIED-MARKER') { throw 'Existing destination command was overwritten' }
    $before = [IO.File]::ReadAllText($env:HOOK_TEST_PATH)
    Install $new (Join-Path $root 'legacy-install') $oldArchive
    if ([IO.File]::ReadAllText($env:HOOK_TEST_PATH) -cne $before) { throw 'Historical archive altered PATH' }
    Write-Host 'GREEN: packaged command, fresh simulated terminal, rerun, foreign precedence and historical archive'
} finally { Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue }
