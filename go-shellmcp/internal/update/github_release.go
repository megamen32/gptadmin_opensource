package update

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const DefaultGitHubReleaseRepo = "megamen32/gptadmin_opensource"

type GitHubReleaseConfig struct {
	Repo           string
	DesiredBuild   int
	CurrentBuild   int
	CurrentExe     string
	HTTPClient     *http.Client
	ReleaseBaseURL string
	// BeforeReplace may fence the running executor after staging is verified.
	BeforeReplace func(context.Context) error
}

type GitHubReleaseResult struct {
	Updated     bool
	Build       int
	Asset       string
	ArchiveSHA  string
	StagedPath  string
	NeedsHelper bool
}

func GitHubAssetName(goos, goarch string) (string, error) {
	arch := ""
	switch goarch {
	case "amd64":
		arch = "x64"
	case "arm64":
		arch = "arm64"
	default:
		return "", fmt.Errorf("self-repair: unsupported arch %q", goarch)
	}
	switch goos {
	case "linux":
		return "gptadmin-ubuntu-" + arch + "-client.tar.gz", nil
	case "android":
		return "gptadmin-android-" + arch + "-client.tar.gz", nil
	case "darwin":
		return "gptadmin-macos-" + arch + "-client.tar.gz", nil
	case "windows":
		return "gptadmin-windows-" + arch + "-client.zip", nil
	default:
		return "", fmt.Errorf("self-repair: unsupported os %q", goos)
	}
}

func ApplyGitHubRelease(ctx context.Context, cfg GitHubReleaseConfig) (GitHubReleaseResult, error) {
	var out GitHubReleaseResult
	if cfg.DesiredBuild <= 0 || cfg.DesiredBuild <= cfg.CurrentBuild {
		return out, nil
	}
	if strings.TrimSpace(cfg.CurrentExe) == "" {
		return out, fmt.Errorf("self-repair: current executable is required")
	}
	repo := strings.TrimSpace(cfg.Repo)
	if repo == "" {
		repo = DefaultGitHubReleaseRepo
	}
	asset, err := GitHubAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return out, err
	}
	out.Build, out.Asset = cfg.DesiredBuild, asset
	base := strings.TrimSpace(cfg.ReleaseBaseURL)
	if base == "" {
		base = fmt.Sprintf("https://github.com/%s/releases/download", repo)
	}
	base = strings.TrimRight(base, "/") + "/v" + strconv.Itoa(cfg.DesiredBuild) + "/"
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	checksums, err := fetchBytes(ctx, client, base+"gptadmin-checksums.txt")
	if err != nil {
		return out, err
	}
	expected, err := checksumForAsset(string(checksums), asset)
	if err != nil {
		return out, err
	}
	workspace, err := newReleaseWorkspace(cfg.CurrentExe)
	if err != nil {
		return out, fmt.Errorf("self-repair: create workspace: %w", err)
	}
	defer os.RemoveAll(workspace)
	archivePath, got, err := downloadTemp(ctx, client, base+asset, workspace, "release-*")
	if err != nil {
		return out, err
	}
	if !strings.EqualFold(got, expected) {
		return out, fmt.Errorf("self-repair: archive sha256 mismatch: got %s want %s", got, expected)
	}
	out.ArchiveSHA = got
	stageDir := workspace
	if runtime.GOOS == "windows" {
		// The independent Windows helper needs the staged file after
		// this function returns and its download workspace is removed.
		stageDir = os.TempDir()
	}
	stageFile, err := os.CreateTemp(stageDir, ".shellmcp-self-repair-*.new")
	if err != nil {
		return out, fmt.Errorf("self-repair: create staged file: %w", err)
	}
	stage := stageFile.Name()
	if err := stageFile.Close(); err != nil {
		_ = os.Remove(stage)
		return out, fmt.Errorf("self-repair: close staged file: %w", err)
	}
	keepStage := false
	defer func() {
		if !keepStage {
			_ = os.Remove(stage)
		}
	}()
	if err := extractShellMCP(archivePath, asset, stage); err != nil {
		return out, err
	}
	if err := os.Chmod(stage, 0o755); err != nil {
		_ = os.Remove(stage)
		return out, fmt.Errorf("self-repair: chmod staged binary: %w", err)
	}
	if runtime.GOOS == "windows" {
		out.Updated, out.StagedPath, out.NeedsHelper = true, stage, true
		keepStage = true
		return out, nil
	}
	if cfg.BeforeReplace != nil {
		if err := cfg.BeforeReplace(ctx); err != nil {
			return out, fmt.Errorf("self-repair: prepare replacement: %w", err)
		}
	}
	if err := replaceUnixExecutable(ctx, stage, cfg.CurrentExe); err != nil {
		_ = os.Remove(stage)
		return out, err
	}
	out.Updated = true
	return out, nil
}

// newReleaseWorkspace prefers a private directory on the executable's
// filesystem, avoiding shared /tmp cleanup during download and extraction.
// Unprivileged or read-only installs retain the private temp-dir fallback.
func newReleaseWorkspace(currentExe string) (string, error) {
	if runtime.GOOS != "windows" {
		if dir, err := os.MkdirTemp(filepath.Dir(currentExe), ".gptadmin-repair-*"); err == nil {
			return dir, nil
		}
	}
	return os.MkdirTemp("", "gptadmin-repair-*")
}

func fetchBytes(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("self-repair: GET %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("self-repair: GET %s: HTTP %d", url, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return b, nil
}

func checksumForAsset(text, asset string) (string, error) {
	for _, line := range strings.Split(text, "\n") {
		parts := strings.Fields(line)
		if len(parts) < 2 {
			continue
		}
		name := strings.TrimPrefix(parts[len(parts)-1], "*")
		if filepath.Base(name) == asset {
			if len(parts[0]) != 64 {
				break
			}
			if _, err := hex.DecodeString(parts[0]); err != nil {
				break
			}
			return strings.ToLower(parts[0]), nil
		}
	}
	return "", fmt.Errorf("self-repair: checksum for %s not found", asset)
}

func downloadTemp(ctx context.Context, client *http.Client, url, dir, pattern string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", UserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("self-repair: download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("self-repair: download HTTP %d", resp.StatusCode)
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", "", err
	}
	name := f.Name()
	h := sha256.New()
	_, cpErr := io.Copy(f, io.TeeReader(resp.Body, h))
	closeErr := f.Close()
	if cpErr != nil {
		os.Remove(name)
		return "", "", cpErr
	}
	if closeErr != nil {
		os.Remove(name)
		return "", "", closeErr
	}
	return name, hex.EncodeToString(h.Sum(nil)), nil
}

func extractShellMCP(archivePath, asset, dst string) error {
	if strings.HasSuffix(asset, ".zip") {
		return extractZipShellMCP(archivePath, dst)
	}
	return extractTarShellMCP(archivePath, dst)
}

func extractTarShellMCP(path, dst string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("self-repair: gzip: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.ToSlash(h.Name)
		if name == "bin/shellmcp" || strings.HasSuffix(name, "/bin/shellmcp") {
			return writeExtracted(dst, tr)
		}
	}
	return fmt.Errorf("self-repair: bin/shellmcp not found in archive")
}

func extractZipShellMCP(path, dst string) error {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, zf := range zr.File {
		name := filepath.ToSlash(zf.Name)
		if name == "bin/shellmcp.exe" || strings.HasSuffix(name, "/bin/shellmcp.exe") {
			r, err := zf.Open()
			if err != nil {
				return err
			}
			defer r.Close()
			return writeExtracted(dst, r)
		}
	}
	return fmt.Errorf("self-repair: bin/shellmcp.exe not found in archive")
}

func writeExtracted(dst string, r io.Reader) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	_, cpErr := io.Copy(f, r)
	closeErr := f.Close()
	if cpErr != nil {
		os.Remove(dst)
		return cpErr
	}
	if closeErr != nil {
		os.Remove(dst)
		return closeErr
	}
	return nil
}

func replaceUnixExecutable(ctx context.Context, staged, current string) error {
	// First try a same-directory temp + rename. This works for normal user
	// installs and avoids cross-filesystem rename problems from /tmp.
	dir := filepath.Dir(current)
	local, err := os.CreateTemp(dir, ".shellmcp-replace-*.new")
	if err == nil {
		localName := local.Name()
		src, openErr := os.Open(staged)
		if openErr == nil {
			_, copyErr := io.Copy(local, src)
			_ = src.Close()
			closeErr := local.Close()
			if copyErr == nil && closeErr == nil && os.Chmod(localName, 0755) == nil {
				if renameErr := os.Rename(localName, current); renameErr == nil {
					_ = os.Remove(staged)
					return nil
				}
			}
		}
		_ = local.Close()
		_ = os.Remove(localName)
	}
	// Root-owned system install: never prompt. A preconfigured sudo policy may
	// allow install; otherwise fail closed and retry on the next repair cycle.
	cmd := exec.CommandContext(ctx, "sudo", "-n", "install", "-m", "0755", staged, current)
	if sudoErr := cmd.Run(); sudoErr != nil {
		return fmt.Errorf("self-repair: replace %s failed (direct=%v, sudo=%w)", current, err, sudoErr)
	}
	_ = os.Remove(staged)
	return nil
}

const WindowsSelfRepairExitCode = 42

func powershellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// Each installation owns a distinct restart task and helper. Never infer the
// default task for a configured side-by-side install.
func windowsRepairTaskNames(configured, currentExe string) (string, string, error) {
	task := strings.TrimSpace(configured)
	if task == "" {
		task = "gptadmin-shellmcp"
	}
	if len(task) > 180 || strings.ContainsAny(task, "\\/:*?\"<>|\r\n\t") || task == "." || task == ".." {
		return "", "", fmt.Errorf("self-repair: invalid Windows task name %q", task)
	}
	for _, ch := range task {
		if ch < 32 || ch == 127 {
			return "", "", fmt.Errorf("self-repair: invalid Windows task name %q", task)
		}
	}
	if strings.TrimSpace(currentExe) == "" {
		return "", "", fmt.Errorf("self-repair: current Windows executable is required")
	}
	normalized := strings.ToLower(strings.ReplaceAll(currentExe, "/", "\\"))
	sum := sha256.Sum256([]byte(normalized))
	return task, task + "-self-repair-" + hex.EncodeToString(sum[:6]), nil
}

// Validate the registered task before stopping the old process, and again in the
// helper before replacement. In particular, a Green executable with an unset or
// incorrect service name must not start the default Blue task.
func windowsOwnedTaskScript(canonicalTask, currentExe string) string {
	// Use Windows path syntax even in cross-platform script generation tests.
	exe := strings.ReplaceAll(currentExe, "/", "\\")
	sep := strings.LastIndex(exe, "\\")
	binDir := exe[:max(0, sep)]
	parent := strings.LastIndex(binDir, "\\")
	root := binDir[:max(0, parent)]
	psLauncher := root + "\\run_shellmcp.ps1"
	cmdLauncher := root + "\\run_shellmcp.cmd"
	return fmt.Sprintf(`
$ownedTask = Get-ScheduledTask -TaskName %s -TaskPath '\' -ErrorAction Stop
$actions = @($ownedTask.Actions)
if ($actions.Count -ne 1) { throw 'self-repair: expected one installation task action' }
$ownedAction = $actions[0]
$program = [IO.Path]::GetFileName([string]$ownedAction.Execute).ToLowerInvariant()
$arguments = [string]$ownedAction.Arguments
$owned = ([string]$ownedAction.Execute).Equals(%s, [StringComparison]::OrdinalIgnoreCase)
$launcherFallback = $false
if ($program -in @('powershell.exe', 'pwsh.exe')) {
    $fileArg = [regex]::Match($arguments, '(?i)(?:^|\s)-File\s+(?:"([^"]+)"|''([^'']+)''|(\S+))\s*$')
    if ($fileArg.Success) {
        $launcher = @($fileArg.Groups[1].Value, $fileArg.Groups[2].Value, $fileArg.Groups[3].Value) | Where-Object { $_ }
        $owned = ([IO.Path]::GetFullPath([string]$launcher)).Equals(%s, [StringComparison]::OrdinalIgnoreCase)
        $launcherFallback = $owned -and (Test-Path -LiteralPath ([string]$launcher) -PathType Leaf)
    }
} elseif ($program -eq 'cmd.exe') {
    $owned = $arguments.Trim().Equals('/c "' + %s + '"', [StringComparison]::OrdinalIgnoreCase)
    $launcherFallback = $owned -and (Test-Path -LiteralPath %s -PathType Leaf)
}
if (-not $owned) { throw 'self-repair: configured task belongs to a different installation' }
`, powershellQuote(canonicalTask), powershellQuote(exe), powershellQuote(psLauncher), powershellQuote(cmdLauncher), powershellQuote(cmdLauncher))
}

func windowsReplaceScript(pid int, canonicalTask, helperTask, currentExe, stagedPath, scriptPath string, _ []string) string {
	return "$ErrorActionPreference='Stop';\n" +
		windowsOwnedTaskScript(canonicalTask, currentExe) +
		fmt.Sprintf(`
Wait-Process -Id %d -ErrorAction SilentlyContinue
for ($i=0; $i -lt 80; $i++) {
    $t = Get-ScheduledTask -TaskName %s -TaskPath '\' -ErrorAction Stop
    if ($t.State -ne 'Running') { break }
    Start-Sleep -Milliseconds 250
}
$ok = $false
for ($i=0; $i -lt 80; $i++) {
    try { Move-Item -Force -LiteralPath %s -Destination %s; $ok=$true; break } catch { Start-Sleep -Milliseconds 250 }
}
if (-not $ok) { exit 31 }
$started = $false
try { Start-ScheduledTask -TaskName %s -TaskPath '\' -ErrorAction Stop } catch { }
for ($i=0; $i -lt 80; $i++) {
    Start-Sleep -Milliseconds 250
    $p = Get-CimInstance Win32_Process -Filter "Name='shellmcp.exe'" -ErrorAction SilentlyContinue | Where-Object { $_.ExecutablePath -and $_.ExecutablePath.Equals(%s, [StringComparison]::OrdinalIgnoreCase) }
    if ($p) { $started=$true; break }
}
if (-not $started) {
    if (-not $launcherFallback) { throw 'self-repair: task restart failed; refusing bare executable fallback without installation configuration' }
    Start-Process -FilePath $ownedAction.Execute -ArgumentList $ownedAction.Arguments -WindowStyle Hidden -ErrorAction Stop
}
try { Unregister-ScheduledTask -TaskName %s -TaskPath '\' -Confirm:$false -ErrorAction SilentlyContinue } catch { }
try { Remove-Item -LiteralPath %s -Force -ErrorAction SilentlyContinue } catch { }
`, pid, powershellQuote(canonicalTask), powershellQuote(stagedPath), powershellQuote(currentExe), powershellQuote(canonicalTask), powershellQuote(currentExe), powershellQuote(helperTask), powershellQuote(scriptPath))
}

func windowsRegisterHelperScript(helperTask, scriptPath string) string {
	arg := "-NoProfile -NonInteractive -ExecutionPolicy Bypass -File \"" + scriptPath + "\""
	return "$ErrorActionPreference='Stop'; " +
		"$action=New-ScheduledTaskAction -Execute 'powershell.exe' -Argument " + powershellQuote(arg) + "; " +
		"$trigger=New-ScheduledTaskTrigger -Once -At (Get-Date).AddSeconds(2); " +
		"$principal=New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest; " +
		"$settings=New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::FromMinutes(5)) -StartWhenAvailable; " +
		"Register-ScheduledTask -TaskName " + powershellQuote(helperTask) + " -TaskPath '\\' -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force | Out-Null; " +
		"Start-ScheduledTask -TaskName " + powershellQuote(helperTask) + " -TaskPath '\\'"
}

func ScheduleWindowsReplace(currentExe, stagedPath string, args []string) error {
	if runtime.GOOS != "windows" {
		return fmt.Errorf("self-repair: windows replacement requested on %s", runtime.GOOS)
	}
	configured := os.Getenv("SHELLMCP_SERVICE_NAME")
	if strings.TrimSpace(configured) == "" {
		configured = os.Getenv("SHELLMCP_TASK_NAME")
	}
	canonicalTask, helperTask, err := windowsRepairTaskNames(configured, currentExe)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(os.TempDir(), ".shellmcp-self-repair-*.ps1")
	if err != nil {
		return fmt.Errorf("self-repair: create Windows helper script: %w", err)
	}
	scriptPath := f.Name()
	script := windowsReplaceScript(os.Getpid(), canonicalTask, helperTask, currentExe, stagedPath, scriptPath, args)
	if _, err = f.WriteString(script); err != nil {
		_ = f.Close()
		_ = os.Remove(scriptPath)
		return fmt.Errorf("self-repair: write Windows helper script: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(scriptPath)
		return fmt.Errorf("self-repair: close Windows helper script: %w", err)
	}
	register := "$ErrorActionPreference='Stop';\n" + windowsOwnedTaskScript(canonicalTask, currentExe) + windowsRegisterHelperScript(helperTask, scriptPath)
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", register)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(scriptPath)
		return fmt.Errorf("self-repair: register Windows helper task: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func GitHubDesiredTag(build int) string { return "v" + strconv.Itoa(build) }
func SelfRepairTimeout() time.Duration  { return 3 * time.Minute }

// LatestBuildFromEnv returns a pinned build number from
// SHELLMCP_LATEST_BUILD when set, otherwise 0 (meaning "use GitHub").
// Operators can use this to bypass a broken release tag without
// rebuilding the binary. Validates that the env value is a positive
// integer; an unparseable value is treated as 0 and surfaces in the
// caller logs.
func LatestBuildFromEnv() int {
	raw := strings.TrimSpace(os.Getenv("SHELLMCP_LATEST_BUILD"))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		log.Printf("self-repair: SHELLMCP_LATEST_BUILD=%q is not a positive integer; ignoring", raw)
		return 0
	}
	return n
}

func LatestGitHubBuild(ctx context.Context, repo string, client *http.Client) (int, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		repo = DefaultGitHubReleaseRepo
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	url := "https://github.com/" + repo + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", UserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("self-repair: latest release: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("self-repair: latest release HTTP %d", resp.StatusCode)
	}
	parts := strings.Split(strings.Trim(resp.Request.URL.Path, "/"), "/")
	if len(parts) == 0 {
		return 0, fmt.Errorf("self-repair: latest release redirect missing tag")
	}
	tag := parts[len(parts)-1]
	build, err := ParseTagBuild(tag)
	if err != nil {
		return 0, err
	}
	return build, nil
}

// ParseTagBuild parses a GitHub release tag into a build number. The
// expected contract is exactly "v<digits>" (e.g. "v190"). Tags with
// prerelease suffixes ("v999.20260906063550", "v190-rc1"), missing
// "v" prefix, or non-positive builds are rejected so a misconfigured
// release cannot silently downgrade or brick the self-repair path.
func ParseTagBuild(tag string) (int, error) {
	if !strings.HasPrefix(tag, "v") {
		return 0, fmt.Errorf("self-repair: latest release tag %q does not start with v", tag)
	}
	suffix := strings.TrimPrefix(tag, "v")
	if suffix == "" {
		return 0, fmt.Errorf("self-repair: latest release tag %q is empty after v", tag)
	}
	for _, r := range suffix {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("self-repair: invalid latest release tag %q (non-numeric suffix %q)", tag, suffix)
		}
	}
	build, err := strconv.Atoi(suffix)
	if err != nil || build <= 0 {
		return 0, fmt.Errorf("self-repair: invalid latest release tag %q (build %d)", tag, build)
	}
	return build, nil
}
