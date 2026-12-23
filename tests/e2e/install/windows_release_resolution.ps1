#Requires -Version 5.1
param([switch]$LiveMetadata, [string]$PublishedMatrix, [string]$PublishedArchive,
      [string]$Installer = (Join-Path $PSScriptRoot '../../../deploy/install_win.ps1'))
$ErrorActionPreference = 'Stop'
$installer = (Resolve-Path -LiteralPath $Installer).Path
$tokens = $errors = $null
$ast = [Management.Automation.Language.Parser]::ParseFile($installer, [ref]$tokens, [ref]$errors)
if ($errors.Count) { throw $errors[0] }
$functions = @('Get-WindowsPackageArch', 'Get-WindowsReleaseText', 'Get-FullReleaseFiles', 'Get-WindowsReleaseCandidates', 'Resolve-WindowsReleasePackage', 'Assert-WindowsPackage')
foreach ($name in $functions) {
    $fn = $ast.Find({ param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq $name }, $true)
    if (-not $fn) { throw "Missing installer function $name." }
    . ([scriptblock]::Create($fn.Extent.Text))
}
$arch = Get-WindowsPackageArch
if ($arch -notin @('x64','arm64')) { throw "Unexpected native architecture $arch." }
$fixtureReleaseOrigin = 'https://github.com/megamen32/gptadmin_opensource/releases'
$fixture = Join-Path ([IO.Path]::GetTempPath()) ([Guid]::NewGuid().ToString('N') + '.zip')
try {
    [IO.File]::WriteAllBytes($fixture, [byte[]](11,23,35))
    $sha = (Get-FileHash -Algorithm SHA256 -LiteralPath $fixture).Hash.ToLowerInvariant()
    $matrix = @{schema='gptadmin.release-matrix/v2'; build_version=102; git_commit=('a'*40); artifacts=@(); node_artifacts=@()}
    foreach ($os in 'windows','ubuntu','macos','android') {
        $ext = if ($os -eq 'windows') { 'zip' } else { 'tar.gz' }
        foreach ($cpu in 'x64','arm64') {
            foreach ($kind in 'client','full') {
                $matrix.artifacts += @{platform=$os; arch=$cpu; edition=$kind; file="bezhands-$os-$cpu-$kind.$ext"; size=3; sha256=$sha}
            }
        }
    }
    foreach ($os in 'linux','darwin') {
        foreach ($cpu in 'amd64','arm64') {
            $matrix.node_artifacts += @{platform=$os; arch=$cpu; file="bezhands-full-$os-$cpu.tar.gz"; sha256=$sha}
        }
    }
    $json = $matrix | ConvertTo-Json -Depth 5
    $files = @('bezhands-release-matrix.json','bezhands-checksums.txt','bezhands-desktop-installers.json','bezhands-setup.exe','bezhands-setup.exe.sha256','bezhands-setup.exe.build.json')
    $files += $matrix.artifacts.file + $matrix.node_artifacts.file
    $files += @($matrix.node_artifacts | ForEach-Object { $_.file + '.sha256' })
    $uploaded = @($files | ForEach-Object { @{name=$_; state='uploaded'; size=3} })
    & {
        function Get-WindowsReleaseText([string]$Uri) {
            if ($Uri -match 'api.github.com.+page=1$') {
                $first = @(1..99 | ForEach-Object { @{tag_name="node-$_"; draft=$false; prerelease=$false; assets=@()} })
                $first += @{tag_name='v9'; name='GPTAdmin v9'; draft=$false; prerelease=$false; assets=$uploaded}
                return (ConvertTo-Json -InputObject $first -Depth 5)
            }
            if ($Uri -match 'api.github.com.+page=2$') {
                $second = @(
                    @{tag_name='v109'; name='Bez Hands v109'; draft=$true; prerelease=$false; assets=$uploaded}
                    @{tag_name='v108'; name='Bez Hands v108'; draft=$false; prerelease=$true; assets=$uploaded}
                    @{tag_name='v107'; name='Bez Hands v107'; draft=$false; prerelease=$false; assets=$uploaded[0..28]}
                    @{tag_name='v102'; name='Bez Hands v102'; draft=$false; prerelease=$false; assets=$uploaded}
                )
                return (ConvertTo-Json -InputObject $second -Depth 5)
            }
            if ($Uri -eq "$fixtureReleaseOrigin/download/v102/bezhands-release-matrix.json") { return $json }
            throw "Unexpected fixture URL $Uri."
        }
        foreach ($platform in @('x64','arm64')) {
            foreach ($edition in @('client','full')) {
                $got = Resolve-WindowsReleasePackage $edition $platform
                if ($got.Url -cne "$fixtureReleaseOrigin/download/v102/bezhands-windows-$platform-$edition.zip") { throw "Incorrect role or architecture: $($got.Url)" }
                Assert-WindowsPackage $fixture $got
            }
        }
        $invalid = $json | ConvertFrom-Json
        $invalid.artifacts[0].edition = 'full'
        $json = $invalid | ConvertTo-Json -Depth 5
        try { $null = Resolve-WindowsReleasePackage 'client' 'x64'; throw 'Missing client was accepted.' }
        catch { if ($_.Exception.Message -notlike '*must contain one verified*') { throw } }
        $invalid = $matrix.Clone()
        $invalid.artifacts = @($matrix.artifacts | Where-Object { $_.edition -ne 'client' })
        $json = $invalid | ConvertTo-Json -Depth 5
        try { $null = Resolve-WindowsReleasePackage 'full' 'x64'; throw 'Incomplete release was accepted.' }
        catch { if ($_.Exception.Message -notlike '*matrix does not match*') { throw } }
        $invalid = $matrix | ConvertTo-Json -Depth 5 | ConvertFrom-Json
        $invalid.artifacts[-1], $invalid.node_artifacts[0] = $invalid.node_artifacts[0], $invalid.artifacts[-1]
        $json = $invalid | ConvertTo-Json -Depth 5
        try { $null = Resolve-WindowsReleasePackage 'full' 'x64'; throw 'Misplaced Node artifact was accepted.' }
        catch { if ($_.Exception.Message -notlike '*matrix does not match*') { throw } }
    }
    & {
        function Get-WindowsReleaseText([string]$Uri) {
            if ($Uri -like 'https://api.github.com/*') { throw 'Anonymous GitHub API rate limited.' }
            if ($Uri -eq 'https://github.com/megamen32/gptadmin_opensource/releases.atom') {
                return "<feed xmlns='http://www.w3.org/2005/Atom'><entry><id>tag:github.com,2008:Repository/1/v102</id><title>Bez Hands v102</title></entry><entry><id>tag:github.com,2008:Repository/1/v104</id><title>Bez Hands v104</title></entry><entry><link rel='alternate' href='https://example.invalid/tag/v1000'/></entry></feed>"
            }
            if ($Uri -eq "$fixtureReleaseOrigin/tag/v104") { return '<a>Pre-release</a><include-fragment src="/releases/expanded_assets/v104">' }
            if ($Uri -eq "$fixtureReleaseOrigin/tag/v102") { return '<include-fragment src="/releases/expanded_assets/v102">' }
            if ($Uri -eq "$fixtureReleaseOrigin/expanded_assets/v102") { return ($files | ForEach-Object { '/releases/download/v102/' + $_ + '"' }) -join '' }
            if ($Uri -eq "$fixtureReleaseOrigin/download/v102/bezhands-release-matrix.json") { return $json }
            throw "Unexpected fallback URL $Uri."
        }
        $result = Resolve-WindowsReleasePackage 'full' 'x64'
        if ($result.Tag -cne 'v102') { throw 'Anonymous Atom fallback selected the wrong release.' }
        [IO.File]::WriteAllBytes($fixture, [byte[]](11,23,36))
        try { Assert-WindowsPackage $fixture $result; throw 'Changed digest was accepted.' }
        catch { if ($_.Exception.Message -notlike '*size or SHA-256 differs*') { throw } }
        [IO.File]::WriteAllBytes($fixture, [byte[]](11,23))
        try { Assert-WindowsPackage $fixture $result; throw 'Changed size was accepted.' }
        catch { if ($_.Exception.Message -notlike '*size or SHA-256 differs*') { throw } }
    }
    if ($PublishedMatrix) {
        $published = Get-Content -Raw -LiteralPath $PublishedMatrix | ConvertFrom-Json
        & {
            function Get-WindowsReleaseCandidates { [pscustomobject]@{Tag="v$($published.build_version)";Version=$published.build_version;FromFeed=$false} }
            function Get-WindowsReleaseText([string]$Uri) { Get-Content -Raw -LiteralPath $PublishedMatrix }
            foreach ($platform in @('x64','arm64')) {
                foreach ($edition in @('client','full')) {
                    $asset=Resolve-WindowsReleasePackage $edition $platform
                    if ($PublishedArchive -and $platform -eq 'x64' -and $edition -eq 'full') { Assert-WindowsPackage $PublishedArchive $asset }
                    Write-Host "Published manifest selected $($asset.Tag) $platform $edition $($asset.Size) bytes."
                }
            }
        }
    }
    if ($LiveMetadata) {
        $real = Resolve-WindowsReleasePackage 'client' $arch
        Write-Host "Public resolver selected $($real.Tag) $($real.Url) $($real.Size) $($real.Sha256)."
    }
    Write-Host 'Windows release resolver verified numeric versions, stable releases, role, native architecture, HTTP fallback, size, and SHA-256.'
} finally { Remove-Item -Force -LiteralPath $fixture -ErrorAction SilentlyContinue }
