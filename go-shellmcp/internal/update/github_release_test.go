package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestGitHubAssetNameMatrix(t *testing.T) {
	cases := []struct{ os, arch, want string }{
		{"linux", "amd64", "gptadmin-ubuntu-x64-client.tar.gz"},
		{"linux", "arm64", "gptadmin-ubuntu-arm64-client.tar.gz"},
		{"darwin", "amd64", "gptadmin-macos-x64-client.tar.gz"},
		{"darwin", "arm64", "gptadmin-macos-arm64-client.tar.gz"},
		{"windows", "amd64", "gptadmin-windows-x64-client.zip"},
		{"windows", "arm64", "gptadmin-windows-arm64-client.zip"},
		{"android", "amd64", "gptadmin-android-x64-client.tar.gz"},
		{"android", "arm64", "gptadmin-android-arm64-client.tar.gz"},
	}
	for _, tc := range cases {
		got, err := GitHubAssetName(tc.os, tc.arch)
		if err != nil || got != tc.want {
			t.Errorf("%s/%s got=%q err=%v want=%q", tc.os, tc.arch, got, err, tc.want)
		}
	}
}

func TestArchiveExtractors(t *testing.T) {
	payload := []byte("shellmcp-binary")
	tarPath := filepath.Join(t.TempDir(), "a.tar.gz")
	var tb bytes.Buffer
	gz := gzip.NewWriter(&tb)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "bin/shellmcp", Mode: 0755, Size: int64(len(payload))})
	_, _ = tw.Write(payload)
	_ = tw.Close()
	_ = gz.Close()
	if err := os.WriteFile(tarPath, tb.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	tarOut := tarPath + ".out"
	if err := extractTarShellMCP(tarPath, tarOut); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(tarOut); !bytes.Equal(got, payload) {
		t.Fatalf("tar payload=%q", got)
	}
	zipPath := filepath.Join(t.TempDir(), "a.zip")
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	zf, _ := zw.Create("bin/shellmcp.exe")
	_, _ = zf.Write(payload)
	_ = zw.Close()
	if err := os.WriteFile(zipPath, zb.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	zipOut := zipPath + ".out"
	if err := extractZipShellMCP(zipPath, zipOut); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(zipOut); !bytes.Equal(got, payload) {
		t.Fatalf("zip payload=%q", got)
	}
}

func TestApplyGitHubReleaseFromFixture(t *testing.T) {
	asset, err := GitHubAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skipf("updater unavailable: %v", err)
	}
	payload := []byte("new-standalone-shellmcp")
	var archive bytes.Buffer
	if runtime.GOOS == "windows" {
		zw := zip.NewWriter(&archive)
		entry, err := zw.Create("bin/shellmcp.exe")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		gz := gzip.NewWriter(&archive)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: "bin/shellmcp", Mode: 0755, Size: int64(len(payload))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	sum := sha256.Sum256(archive.Bytes())
	mux := http.NewServeMux()
	mux.HandleFunc("/v9/gptadmin-checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), asset)
	})
	mux.HandleFunc("/v9/"+asset, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(archive.Bytes()) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	exe := filepath.Join(t.TempDir(), "shellmcp")
	if err := os.WriteFile(exe, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	cfg := GitHubReleaseConfig{DesiredBuild: 9, CurrentBuild: 8, CurrentExe: exe, ReleaseBaseURL: srv.URL}
	if runtime.GOOS == "windows" {
		cfg.BeforeReplace = func(context.Context) error { t.Error("Windows must defer replacement to its helper"); return nil }
		res, err := ApplyGitHubRelease(context.Background(), cfg)
		if res.StagedPath != "" {
			defer os.Remove(res.StagedPath)
		}
		if err != nil || !res.Updated || !res.NeedsHelper || res.Build != 9 || res.Asset != asset {
			t.Fatalf("Windows must stage the selected client package: %+v, %v", res, err)
		}
		if got, err := os.ReadFile(res.StagedPath); err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("Windows staged executable: %q, %v", got, err)
		}
		if got, err := os.ReadFile(exe); err != nil || string(got) != "old" {
			t.Fatalf("Windows live binary changed before its helper: %q, %v", got, err)
		}
		return
	}
	// A refused drain must leave the live executable untouched. A writable
	// install must not depend on a usable shared temporary directory.
	t.Setenv("TMPDIR", filepath.Join(filepath.Dir(exe), "unavailable-tmp"))
	cfg.BeforeReplace = func(context.Context) error { return fmt.Errorf("executor still busy") }
	if res, err := ApplyGitHubRelease(context.Background(), cfg); err == nil || res.Updated {
		t.Fatalf("replacement was not refused: %+v, %v", res, err)
	}
	if got, err := os.ReadFile(exe); err != nil || string(got) != "old" {
		t.Fatalf("live binary changed before drain: %q, %v", got, err)
	}
	cfg.BeforeReplace = func(context.Context) error { return nil }
	res, err := ApplyGitHubRelease(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Updated || res.Build != 9 {
		t.Fatalf("result=%+v", res)
	}
	got, _ := os.ReadFile(exe)
	if !bytes.Equal(got, payload) {
		t.Fatalf("got=%q", got)
	}
	entries, err := os.ReadDir(filepath.Dir(exe))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(exe) {
		t.Fatalf("repair workspace leaked: %v", entries)
	}
}

func TestLatestBuildFromEnvHonorsPositiveIntegerAndIgnoresGarbage(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want int
	}{
		{name: "empty", env: "", want: 0},
		{name: "spaces only", env: "   ", want: 0},
		{name: "positive", env: "190", want: 190},
		{name: "pinned build 200", env: "200", want: 200},
		{name: "with whitespace", env: " 42 ", want: 42},
		{name: "zero rejected", env: "0", want: 0},
		{name: "negative rejected", env: "-1", want: 0},
		{name: "alpha rejected", env: "v190", want: 0},
		{name: "decimal rejected", env: "1.5", want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SHELLMCP_LATEST_BUILD", tc.env)
			got := LatestBuildFromEnv()
			if got != tc.want {
				t.Fatalf("env=%q got=%d want=%d", tc.env, got, tc.want)
			}
		})
	}
}

func TestParseTagBuildAcceptsNumericAndRejectsPrerelease(t *testing.T) {
	cases := []struct {
		name      string
		tag       string
		wantBuild int
		wantErr   bool
	}{
		{name: "numeric tag ok", tag: "v190", wantBuild: 190},
		{name: "single digit ok", tag: "v1", wantBuild: 1},
		{name: "large numeric ok", tag: "v9999999", wantBuild: 9999999},
		{name: "prerelease dotted rejected", tag: "v999.20260906063550", wantErr: true},
		{name: "rc suffix rejected", tag: "v190-rc1", wantErr: true},
		{name: "alpha suffix rejected", tag: "v190a", wantErr: true},
		{name: "empty tag rejected", tag: "", wantErr: true},
		{name: "no v prefix rejected", tag: "190", wantErr: true},
		{name: "v only rejected", tag: "v", wantErr: true},
		{name: "zero build rejected", tag: "v0", wantErr: true},
		{name: "negative sign rejected", tag: "v-1", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			build, err := ParseTagBuild(tc.tag)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got build=%d", build)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if build != tc.wantBuild {
				t.Fatalf("build=%d want=%d", build, tc.wantBuild)
			}
		})
	}
}

func TestChecksumForAssetRejectsMissingOrMalformed(t *testing.T) {
	if _, err := checksumForAsset("deadbeef  x.tar.gz\n", "x.tar.gz"); err == nil {
		t.Fatal("expected malformed checksum error")
	}
	if _, err := checksumForAsset(strings.Repeat("a", 64)+"  y.tar.gz\n", "x.tar.gz"); err == nil {
		t.Fatal("expected missing checksum error")
	}
}

func TestWindowsReplaceScriptRestartsCanonicalTaskBeforeLauncherFallback(t *testing.T) {
	script := windowsReplaceScript(123, "gptadmin-shellmcp", "gptadmin-shellmcp-self-repair", `C:\ProgramData\gptadmin\bin\shellmcp.exe`, `C:\Temp\shellmcp.new`, `C:\Windows\Temp\gptadmin-shellmcp-self-repair.ps1`, []string{"--flag", "value"})
	for _, want := range []string{"Get-ScheduledTask -TaskName 'gptadmin-shellmcp'", "Start-ScheduledTask -TaskName 'gptadmin-shellmcp'", "Get-CimInstance Win32_Process", "Start-Process -FilePath $ownedAction.Execute"} {
		if !strings.Contains(script, want) {
			t.Fatalf("generated Windows replacement script missing %q: %s", want, script)
		}
	}
	if strings.Index(script, "Start-ScheduledTask") > strings.Index(script, "Start-Process -FilePath $ownedAction.Execute") {
		t.Fatalf("launcher fallback appears before canonical task start: %s", script)
	}
}

func TestWindowsRepairUsesIndependentSystemTaskAndCanonicalRestart(t *testing.T) {
	scriptPath := `C:\Windows\Temp\gptadmin-shellmcp-self-repair.ps1`
	script := windowsReplaceScript(123, "gptadmin-shellmcp", "gptadmin-shellmcp-self-repair", `C:\ProgramData\gptadmin\bin\shellmcp.exe`, `C:\Windows\Temp\shellmcp.new`, scriptPath, []string{"--flag", "value"})
	for _, want := range []string{"Wait-Process -Id 123", "Get-ScheduledTask -TaskName 'gptadmin-shellmcp'", "Start-ScheduledTask -TaskName 'gptadmin-shellmcp'", "Unregister-ScheduledTask -TaskName 'gptadmin-shellmcp-self-repair'", "Start-Process -FilePath $ownedAction.Execute"} {
		if !strings.Contains(script, want) {
			t.Fatalf("helper script missing %q: %s", want, script)
		}
	}
	register := windowsRegisterHelperScript("gptadmin-shellmcp-self-repair", scriptPath)
	for _, want := range []string{"Register-ScheduledTask", "New-ScheduledTaskPrincipal -UserId 'SYSTEM'", "Start-ScheduledTask -TaskName 'gptadmin-shellmcp-self-repair'"} {
		if !strings.Contains(register, want) {
			t.Fatalf("registration script missing %q: %s", want, register)
		}
	}
	if WindowsSelfRepairExitCode == 0 {
		t.Fatal("Windows self-repair exit code must be non-zero so Task Scheduler restart policy is a fallback")
	}
}

func TestWindowsReplaceScriptKeepsGreenRestartInOwnedInstall(t *testing.T) {
	script := windowsReplaceScript(123, "gptadmin-shellmcp-green", "gptadmin-shellmcp-green-self-repair", `C:\ProgramData\gptadmin-green\bin\shellmcp.exe`, `C:\Temp\shellmcp.new`, `C:\Temp\green-update.ps1`, nil)
	if strings.Contains(script, "Start-Process -FilePath 'C:\\ProgramData\\gptadmin-green\\bin\\shellmcp.exe'") {
		t.Fatal("bare binary fallback drops the Green installation environment")
	}
	if !strings.Contains(script, "run_shellmcp.ps1") {
		t.Fatal("Green recovery must restart the install's own environment loader")
	}
	if strings.Contains(script, "-TaskName 'gptadmin-shellmcp'") {
		t.Fatal("Green recovery must never target the Blue task")
	}
}

func TestWindowsRepairTasksAreIsolatedAndValidated(t *testing.T) {
	blueExe := "C:\\ProgramData\\gptadmin\\bin\\shellmcp.exe"
	greenExe := "C:\\ProgramData\\gptadmin-green\\bin\\shellmcp.exe"
	blue, blueHelper, err := windowsRepairTaskNames("", blueExe)
	if err != nil || blue != "gptadmin-shellmcp" {
		t.Fatalf("default install task=%q error=%v", blue, err)
	}
	green, greenHelper, err := windowsRepairTaskNames("gptadmin-shellmcp-green", greenExe)
	if err != nil || green != "gptadmin-shellmcp-green" {
		t.Fatalf("green install task=%q error=%v", green, err)
	}
	if blueHelper == greenHelper || !strings.HasPrefix(greenHelper, green+"-self-repair-") {
		t.Fatalf("helper tasks must be install-scoped: blue=%q green=%q", blueHelper, greenHelper)
	}
	_, alternateHelper, err := windowsRepairTaskNames(green, blueExe)
	if err != nil || alternateHelper == greenHelper {
		t.Fatalf("helper task must distinguish paths even if task names are misconfigured: %q %v", alternateHelper, err)
	}
	_, sameHelper, err := windowsRepairTaskNames(green, strings.ToUpper(strings.ReplaceAll(greenExe, "\\", "/")))
	if err != nil || sameHelper != greenHelper {
		t.Fatalf("Windows path case/separators must not create a second helper: %q %v", sameHelper, err)
	}
	for _, name := range []string{"..", "folder\\another-task", "bad*name", "bad?name", "bad\nname", strings.Repeat("x", 181)} {
		if _, _, err := windowsRepairTaskNames(name, greenExe); err == nil {
			t.Errorf("unsafe task name %q was accepted", name)
		}
	}
}

func TestWindowsHelperRegistrationUsesLiteralFileQuotes(t *testing.T) {
	script := windowsRegisterHelperScript("green-repair", "C:\\Windows\\Temp\\green helper.ps1")
	if strings.ContainsRune(script, rune(96)) {
		t.Fatal("single-quoted PowerShell action arguments must not contain literal backtick escapes")
	}
	if !strings.Contains(script, "-File \"C:\\Windows\\Temp\\green helper.ps1\"") {
		t.Fatalf("helper file path must be quoted in the registered task arguments: %s", script)
	}
}

// These are parser and ownership predicate unit tests. A temporary PowerShell
// function supplies task metadata; live Task Scheduler behavior is tested by the
// real install/update acceptance flow.
func TestWindowsOwnedTaskRejectsAnotherInstallation(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("native PowerShell predicate unit test")
	}
	exe := "C:\\ProgramData\\gptadmin-green\\bin\\shellmcp.exe"
	cases := []struct {
		name, execute, args string
		want                bool
	}{
		{"green launcher", "powershell.exe", "-NoProfile -ExecutionPolicy Bypass -File \"C:\\ProgramData\\gptadmin-green\\run_shellmcp.ps1\"", true},
		{"blue launcher", "powershell.exe", "-NoProfile -ExecutionPolicy Bypass -File \"C:\\ProgramData\\gptadmin\\run_shellmcp.ps1\"", false},
		{"legacy direct green", exe, "", true},
		{"legacy direct blue", "C:\\ProgramData\\gptadmin\\bin\\shellmcp.exe", "", false},
		{"green cmd launcher", "cmd.exe", "/c \"C:\\ProgramData\\gptadmin-green\\run_shellmcp.cmd\"", true},
		{"blue cmd launcher", "cmd.exe", "/c \"C:\\ProgramData\\gptadmin\\run_shellmcp.cmd\"", false},
		{"extra script args", "powershell.exe", "-File \"C:\\ProgramData\\gptadmin-green\\run_shellmcp.ps1\" -other", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := "$ErrorActionPreference='Stop'; function Get-ScheduledTask { [pscustomobject]@{ Actions=@([pscustomobject]@{Execute=" + powershellQuote(tc.execute) + "; Arguments=" + powershellQuote(tc.args) + "}) } };\n" + windowsOwnedTaskScript("gptadmin-shellmcp-green", exe)
			out, err := exec.Command("powershell.exe", windowsPowerShellArgs(script)...).CombinedOutput()
			if (err == nil) != tc.want {
				t.Fatalf("owned=%v want=%v: %v %s", err == nil, tc.want, err, out)
			}
		})
	}
}

func TestWindowsPowerShellEncodedCommandPreservesTaskActionQuotes(t *testing.T) {
	shell := "powershell.exe"
	if runtime.GOOS != "windows" {
		shell = "pwsh"
	}
	if _, err := exec.LookPath(shell); err != nil {
		t.Skip("PowerShell unavailable")
	}
	action := `-NoProfile -File "C:\Program Data\тест\run_shellmcp.ps1"`
	script := "[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false); " +
		"[Console]::Write(" + powershellQuote(action) + ")"
	args := windowsPowerShellArgs(script)
	if len(args) != 6 || args[4] != "-EncodedCommand" || strings.ContainsAny(args[5], " \"'\r\n") {
		t.Fatalf("PowerShell must receive script as one opaque encoded argument: %q", args)
	}
	got, err := exec.Command(shell, args...).CombinedOutput()
	if err != nil || string(got) != action {
		t.Fatalf("task action quoting changed across native argument transport: %q, %v", got, err)
	}
}

func TestWindowsGeneratedScriptsParse(t *testing.T) {
	shell := "powershell.exe"
	if runtime.GOOS != "windows" {
		shell = "pwsh"
	}
	if _, err := exec.LookPath(shell); err != nil {
		t.Skip("PowerShell parser unavailable")
	}
	dir := t.TempDir()
	exe := "C:\\ProgramData\\gptadmin-green\\bin\\shellmcp.exe"
	scripts := []string{
		windowsReplaceScript(123, "gptadmin-shellmcp-green", "gptadmin-shellmcp-green-repair", exe, filepath.Join(dir, "new.exe"), filepath.Join(dir, "helper.ps1"), nil),
		windowsOwnedTaskScript("gptadmin-shellmcp-green", exe) + windowsRegisterHelperScript("gptadmin-shellmcp-green-repair", filepath.Join(dir, "helper.ps1")),
	}
	for i, script := range scripts {
		path := filepath.Join(dir, fmt.Sprintf("script-%d.ps1", i))
		if err := os.WriteFile(path, []byte(script), 0600); err != nil {
			t.Fatal(err)
		}
		check := "$tokens=$null; $errors=$null; [System.Management.Automation.Language.Parser]::ParseFile(" + powershellQuote(path) + ",[ref]$tokens,[ref]$errors) | Out-Null; if ($errors.Count) { $errors | Out-String | Write-Output; exit 1 }"
		if out, err := exec.Command(shell, "-NoProfile", "-NonInteractive", "-Command", check).CombinedOutput(); err != nil {
			t.Fatalf("PowerShell parser rejected generated script %d: %v %s", i, err, out)
		}
	}
}

func TestWindowsRepairPreservesRollbackUntilRestartIsVerified(t *testing.T) {
	script := windowsReplaceScript(123, "gptadmin-shellmcp-green", "gptadmin-shellmcp-green-repair", `C:\ProgramData\gptadmin-green\bin\shellmcp.exe`, `D:\Temp\new.exe`, `D:\Temp\helper.ps1`, nil)
	first := strings.Index(script, "[IO.File]::Replace($candidate, $current, $backup)")
	restart := strings.Index(script, "if (-not (Start-VerifiedInstallation))")
	rollback := strings.Index(script, "[IO.File]::Replace($backup, $current, $rejected)")
	if first < 0 || restart <= first || rollback <= restart {
		t.Fatal("repair must preserve the previous bytes until the owned installation restarts, and restore them on failure")
	}
}

func TestWindowsRepairScriptRestoresBytesWhenNewProcessNeverStabilizes(t *testing.T) {
	shell := "powershell.exe"
	if runtime.GOOS != "windows" {
		shell = "pwsh"
	}
	if _, err := exec.LookPath(shell); err != nil {
		t.Skip("PowerShell unavailable for rollback script fixture")
	}
	d := t.TempDir()
	current := filepath.Join(d, "shellmcp.exe")
	stage := filepath.Join(d, "stage.new")
	helper := filepath.Join(d, "owned-helper.ps1")
	for path, contents := range map[string]string{current: "original", stage: "candidate"} {
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Real PowerShell and same-volume byte replacement; only Scheduler and
	// CIM are synthetic here. The dedicated Windows CI step uses both live.
	fixture := fmt.Sprintf(`$script:ready=$false
function Get-ScheduledTask {
    [pscustomobject]@{ Actions=@([pscustomobject]@{Execute=%s; Arguments='' }); State='Ready' }
}
function Start-ScheduledTask {
    $script:ready=([IO.File]::ReadAllText(%s) -ceq 'original')
}
function Get-CimInstance {
    if ($script:ready) { [pscustomobject]@{ExecutablePath=%s; ProcessId=456} }
}
function Wait-Process {}
function Start-Sleep {}
function Stop-ScheduledTask {}
function Unregister-ScheduledTask {}
`, powershellQuote(strings.ReplaceAll(current, "/", "\\")), powershellQuote(current), powershellQuote(current))
	fixture += windowsReplaceScript(123, "fixture-task", "fixture-helper", current, stage, helper, nil)
	if err := os.WriteFile(helper, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, shell, "-NoProfile", "-NonInteractive", "-File", helper).CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("previous executable restored")) {
		t.Fatalf("helper did not report rollback: %v: %s", err, out)
	}
	if got, err := os.ReadFile(current); err != nil || string(got) != "original" {
		t.Fatalf("previous executable not restored exactly: %q, %v", got, err)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("private stage leaked: %v", err)
	}
}
