package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const windowsNativeFixtureRoot = "GPTADMIN_TEST_WINDOWS_RESTART_ROOT"

type windowsNativeReleaseTransport func(*http.Request) (*http.Response, error)

func (f windowsNativeReleaseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestWindowsNativeSelfRepairRestart(t *testing.T) {
	if root := os.Getenv(windowsNativeFixtureRoot); root != "" {
		runWindowsNativeRestartChild(t, root)
		return
	}
	if os.Getenv("GPTADMIN_WINDOWS_NATIVE_UPDATER_TEST") != "1" {
		t.Skip("requires an explicitly designated disposable Windows SYSTEM-task runner")
	}
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" {
		t.Fatal("native scheduler acceptance is permitted only on its designated GitHub-hosted CI runner")
	}
	for _, mode := range []string{"success", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			runWindowsNativeRestartParent(t, original, mode)
		})
	}
}

func runWindowsNativeRestartParent(t *testing.T, original []byte, mode string) {
	t.Helper()
	shortRoot := t.TempDir()
	root := windowsFixtureLongPath(t, shortRoot)
	if strings.EqualFold(root, shortRoot) {
		t.Fatalf("native fixture requires a real Windows 8.3 alias to verify ownership normalization")
	}
	current := filepath.Join(root, "bin", "shellmcp.exe")
	if err := os.Mkdir(filepath.Dir(current), 0700); err != nil {
		t.Fatal(err)
	}
	writeWindowsFixture(t, current, string(original))
	writeWindowsFixture(t, filepath.Join(root, "mode"), mode)
	var random [10]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("gptadmin-ci-native-updater-%x", random)
	_, helper, err := windowsRepairTaskNames(name, current)
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(root, "run_shellmcp.ps1")
	temp := filepath.Join(root, "task-temp")
	if err := os.Mkdir(temp, 0700); err != nil {
		t.Fatal(err)
	}
	writeWindowsFixture(t, launcher, fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$env:%s = %s
$env:SHELLMCP_SERVICE_NAME = %s
$env:SHELLMCP_TASK_NAME = %s
$env:TEMP = %s
$env:TMP = %s
& %s '-test.run=^TestWindowsNativeSelfRepairRestart$' '-test.v' *> %s
exit $LASTEXITCODE
`, windowsNativeFixtureRoot, powershellQuote(root), powershellQuote(name), powershellQuote(name),
		powershellQuote(temp), powershellQuote(temp), powershellQuote(current), powershellQuote(filepath.Join(root, "child.log"))))

	// Neither task is reused or overwritten. A CI runner can fail here for
	// lacking permission instead of silently turning native coverage green.
	registered := false
	defer func() {
		if !registered {
			return
		}
		if err := os.WriteFile(filepath.Join(root, "stop"), nil, 0600); err != nil {
			t.Errorf("signal the owned fixture child to stop: %v", err)
		}
		cleanup := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
foreach ($name in @(%s, %s)) {
    $task = Get-ScheduledTask -TaskName $name -TaskPath '\' -ErrorAction SilentlyContinue
    if (-not $task) { continue }
    $action = @($task.Actions)
    if ($action.Count -ne 1 -or -not ([string]$action[0].Arguments).Contains(%s)) {
         throw 'refusing cleanup of a task not owned by the native fixture'
    }
    if ($task.State -eq 'Running') {
        Stop-ScheduledTask -TaskName $name -TaskPath '\' -ErrorAction Stop
    }
    Unregister-ScheduledTask -TaskName $name -TaskPath '\' -Confirm:$false -ErrorAction Stop
}
`, powershellQuote(helper), powershellQuote(name), powershellQuote(root))
		if out, err := windowsFixturePowerShell(cleanup, 20*time.Second); err != nil {
			t.Errorf("cleanup owned Windows fixture tasks: %v: %s", err, out)
		}
	}()
	args := "-NoProfile -NonInteractive -ExecutionPolicy Bypass -File \"" + launcher + "\""
	register := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
if (Get-ScheduledTask -TaskName %s -TaskPath '\' -ErrorAction SilentlyContinue) { throw 'fixture task already exists' }
$a = New-ScheduledTaskAction -Execute 'powershell.exe' -Argument %s
$p = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
$s = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::FromMinutes(3))
Register-ScheduledTask -TaskName %s -TaskPath '\' -Action $a -Principal $p -Settings $s | Out-Null
`, powershellQuote(name), powershellQuote(args), powershellQuote(name))
	// Cleanup is also attempted after a registration timeout. The unique task
	// is removed only if its action resolves within this self-owned fixture.
	registered = true
	if out, err := windowsFixturePowerShell(register, 20*time.Second); err != nil {
		t.Fatalf("native Windows acceptance requires an actual SYSTEM Scheduled Task: %v: %s", err, out)
	}
	// Exercise the product's exact ownership predicate against the live
	// registered action before asking the child to stage or replace anything.
	ownership := "$ErrorActionPreference = 'Stop';\n" + windowsOwnedTaskScript(name, current)
	if out, err := windowsFixturePowerShell(ownership, 15*time.Second); err != nil {
		inspect := "$task = Get-ScheduledTask -TaskName " + powershellQuote(name) + " -TaskPath '\\' -ErrorAction Stop; $task.Actions | Select-Object Execute,Arguments | ConvertTo-Json -Compress"
		action, inspectErr := windowsFixturePowerShell(inspect, 10*time.Second)
		t.Fatalf("native fixture ownership preflight: %v: %s; expected launcher %q for executable %q, got action %s (readback: %v)", err, out, launcher, current, action, inspectErr)
	}
	aliasExe := filepath.Join(shortRoot, "bin", "shellmcp.exe")
	aliasOwnership := "$ErrorActionPreference = 'Stop';\n" + windowsOwnedTaskScript(name, aliasExe)
	if out, err := windowsFixturePowerShell(aliasOwnership, 15*time.Second); err != nil {
		t.Fatalf("owned Scheduled Task was rejected for an actual 8.3 executable path: %v: %s", err, out)
	}
	foreignRoot := filepath.Join(root, "other-installation")
	foreignExe := filepath.Join(foreignRoot, "bin", "shellmcp.exe")
	if err := os.MkdirAll(filepath.Dir(foreignExe), 0700); err != nil {
		t.Fatal(err)
	}
	writeWindowsFixture(t, foreignExe, "foreign fixture")
	writeWindowsFixture(t, filepath.Join(foreignRoot, "run_shellmcp.ps1"), "# foreign fixture")
	foreignOwnership := "$ErrorActionPreference = 'Stop';\n" + windowsOwnedTaskScript(name, foreignExe)
	if out, err := windowsFixturePowerShell(foreignOwnership, 15*time.Second); err == nil || !bytes.Contains(out, []byte("configured task belongs to a different installation")) {
		t.Fatalf("ownership guard must explicitly reject an existing foreign installation: %v: %s", err, out)
	}
	start := "Start-ScheduledTask -TaskName " + powershellQuote(name) + " -TaskPath '\\' -ErrorAction Stop"
	if out, err := windowsFixturePowerShell(start, 15*time.Second); err != nil {
		t.Fatalf("start owned Windows task: %v: %s", err, out)
	}

	selected := waitWindowsFixture(t, root, "staged", 35*time.Second)
	payload := append(append([]byte(nil), original...), windowsFixtureMarker(mode)...)
	if want := fmt.Sprintf("1250 %x", sha256.Sum256(payload)); selected != want {
		t.Fatalf("the sibling stage must contain the selected 1250 checksum, got %q want %q", selected, want)
	}
	oldPID := waitWindowsFixture(t, root, "original-pid", 5*time.Second)
	var result, wanted string
	if mode == "success" {
		result = waitWindowsFixture(t, root, "replacement-pid", 35*time.Second)
		wanted = string(payload)
	} else {
		_ = waitWindowsFixture(t, root, "rejected-pid", 35*time.Second)
		result = waitWindowsFixture(t, root, "restored-pid", 85*time.Second)
		wanted = string(original)
	}
	if pid, err := strconv.Atoi(result); err != nil || pid <= 0 || result == oldPID {
		t.Fatalf("native Scheduled Task must start a distinct exact-path process, old=%q latest=%q", oldPID, result)
	}
	readback, err := os.ReadFile(current)
	if err != nil || string(readback) != wanted {
		t.Fatalf("unexpected executable after native %s, sha256=%x: %v", mode, sha256.Sum256(readback), err)
	}
	confirm := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$p = Get-CimInstance Win32_Process -Filter 'ProcessId=%s'
if (-not $p -or -not ([string]$p.ExecutablePath).Equals(%s, [StringComparison]::OrdinalIgnoreCase)) { throw 'incorrect running executable identity' }
$task = Get-ScheduledTask -TaskName %s -TaskPath '\' -ErrorAction Stop
if ($task.State -ne 'Running') { throw 'the canonical installation task did not restart; detached launcher fallback does not satisfy native acceptance' }
for ($i=0; $i -lt 100; $i++) {
    if (-not (Get-ScheduledTask -TaskName %s -TaskPath '\' -ErrorAction SilentlyContinue)) { exit 0 }
    Start-Sleep -Milliseconds 100
}
throw 'one-shot Windows helper did not remove its own task'
`, result, powershellQuote(current), powershellQuote(name), powershellQuote(helper))
	if out, err := windowsFixturePowerShell(confirm, 18*time.Second); err != nil {
		t.Fatalf("native Windows restart readback: %v: %s", err, out)
	}
}

func runWindowsNativeRestartChild(t *testing.T, root string) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(filepath.Clean(exe), filepath.Join(root, "bin", "shellmcp.exe")) {
		t.Fatalf("refusing to alter nonfixture executable: %q", exe)
	}
	modeBytes, err := os.ReadFile(filepath.Join(root, "mode"))
	if err != nil {
		t.Fatal(err)
	}
	mode := string(modeBytes)
	if mode != "success" && mode != "rollback" {
		t.Fatalf("unknown native fixture mode %q", mode)
	}
	original, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	pid := strconv.Itoa(os.Getpid())
	if bytes.HasSuffix(original, windowsFixtureMarker(mode)) {
		if mode == "rollback" {
			writeWindowsFixture(t, filepath.Join(root, "rejected-pid"), pid)
			os.Exit(83) // the scheduled replacement never became healthy
		}
		writeWindowsFixture(t, filepath.Join(root, "replacement-pid"), pid)
		waitWindowsFixture(t, root, "stop", 2*time.Minute)
		return
	}
	originalMarker, err := os.OpenFile(filepath.Join(root, "original-pid"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if os.IsExist(err) {
		writeWindowsFixture(t, filepath.Join(root, "restored-pid"), pid)
		waitWindowsFixture(t, root, "stop", 2*time.Minute)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := originalMarker.WriteString(pid); err != nil {
		t.Fatal(err)
	}
	if err := originalMarker.Close(); err != nil {
		t.Fatal(err)
	}

	payload := append(original, windowsFixtureMarker(mode)...)
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	entry, err := z.Create("bin/shellmcp.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	name, err := GitHubAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: windowsNativeReleaseTransport(func(req *http.Request) (*http.Response, error) {
		var body []byte
		switch req.URL.Path {
		case "/repos/owner/repo/releases":
			body = []byte(nativeWindowsPublishedFixture)
		case "/owner/repo/releases/download/v1250/gptadmin-checksums.txt":
			body = []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(archive.Bytes()), name))
		case "/owner/repo/releases/download/v1250/" + name:
			body = archive.Bytes()
		default:
			return nil, fmt.Errorf("unexpected fixture HTTP request: %s", req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	next, err := NextGitHubBuild(ctx, "owner/repo", client, 1249, 1251)
	if err != nil || next != 1250 {
		t.Fatalf("select next published Windows client: %d, %v", next, err)
	}
	staged, err := ApplyGitHubRelease(ctx, GitHubReleaseConfig{
		Repo: "owner/repo", CurrentBuild: 1249, DesiredBuild: next, CurrentExe: exe, HTTPClient: client,
	})
	if err != nil || !staged.Updated || !staged.NeedsHelper || staged.Build != next {
		t.Fatalf("persist validated Windows stage: %+v, %v", staged, err)
	}
	actual, err := os.ReadFile(staged.StagedPath)
	if err != nil || !bytes.Equal(actual, payload) {
		t.Fatalf("staging did not persist the verified package: %v", err)
	}
	writeWindowsFixture(t, filepath.Join(root, "staged"), fmt.Sprintf("%d %x", staged.Build, sha256.Sum256(actual)))
	if err := ScheduleWindowsReplace(exe, staged.StagedPath, os.Args[1:]); err != nil {
		t.Fatal(err)
	}
	os.Exit(WindowsSelfRepairExitCode)
}

func windowsFixtureMarker(mode string) []byte {
	return []byte("GPTADMIN-NATIVE-WINDOWS-FIXTURE:" + mode)
}

func writeWindowsFixture(t *testing.T, path, value string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func waitWindowsFixture(t *testing.T, root, name string, timeout time.Duration) string {
	t.Helper()
	path := filepath.Join(root, name)
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); {
		if value, err := os.ReadFile(path); err == nil {
			return string(value)
		}
		time.Sleep(100 * time.Millisecond)
	}
	log, _ := os.ReadFile(filepath.Join(root, "child.log"))
	t.Fatalf("missing owned Windows fixture result %s: %s", name, log)
	return ""
}

// Use the canonical spelling that Win32_Process can report. Keep t.TempDir's
// original spelling as the actual short-alias ownership regression input.
func windowsFixtureLongPath(t *testing.T, path string) string {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]uint16, 32768)
	n, err := windows.GetLongPathName(name, &buffer[0], uint32(len(buffer)))
	if err != nil || n == 0 || int(n) >= len(buffer) {
		t.Fatalf("cannot resolve native Windows fixture directory: %v", err)
	}
	return windows.UTF16ToString(buffer[:n])
}

func windowsFixturePowerShell(script string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, "powershell.exe", windowsPowerShellArgs(script)...).CombinedOutput()
}
