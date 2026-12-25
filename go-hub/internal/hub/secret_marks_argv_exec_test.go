package hub

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The helper is this test binary. It prints its arguments after "--", each
// terminated by NUL, and exits before the testing package prints PASS.
func TestArgvMarkEchoHelper(t *testing.T) {
	if os.Getenv("GPTADMIN_ARGV_HELPER") != "1" {
		return
	}
	args := os.Args
	for i, arg := range args {
		if arg == "--" {
			args = args[i+1:]
			break
		}
	}
	var out strings.Builder
	for _, arg := range args {
		out.WriteString(arg)
		out.WriteByte(0)
	}
	os.Stdout.WriteString(out.String())
	os.Exit(0)
}

// runArgvMarkThroughOS rewrites argv, runs the result with os/exec, and returns
// the arguments the helper received. The value reaches the helper only through
// the environment names that the rewrite reports.
func runArgvMarkThroughOS(t *testing.T, argv []string, value string, pathDir string) []string {
	t.Helper()
	scan := rewriteArgvMarks(argv, strings.Join(argv, "\x00"), 1)
	cmd := exec.Command(scan.argv[0], scan.argv[1:]...)
	cmd.Env = append(os.Environ(), "GPTADMIN_ARGV_HELPER=1")
	if pathDir != "" {
		cmd.Env = append(cmd.Env, "PATH="+pathDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	for name, key := range scan.env {
		if key != "k" {
			t.Fatalf("unexpected mark %q", key)
		}
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("run %q: %v", scan.argv, err)
	}
	parts := strings.Split(string(stdout), "\x00")
	return parts[:len(parts)-1]
}

// Values that a shell would mangle if they were pasted into the command text.
var argvMarkValues = []string{
	"p w",
	`a'b"c$d` + "`" + `e;f*g`,
	"line1\nline2",
	"Привет 🔑",
	"-n",
	"--",
	"=x",
	"  lead and trail  ",
	`back\slash`,
	"%s %d",
	"",
}

func TestArgvMarkBytesIdenticalThroughOS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("argv marks are not expanded on Windows")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	flags := []string{self, "-test.run=^TestArgvMarkEchoHelper$", "--"}
	for _, value := range argvMarkValues {
		t.Run(value, func(t *testing.T) {
			argv := append(append([]string(nil), flags...), "A<secret:k>B", "<secret:k>", "", "-tail", "x=<secret:k>")
			got := runArgvMarkThroughOS(t, argv, value, "")
			want := []string{"A" + value + "B", value, "", "-tail", "x=" + value}
			if strings.Join(got, "\x01") != strings.Join(want, "\x01") {
				t.Fatalf("received % q\n    want % q", got, want)
			}
		})
	}
}

func TestArgvMarkShellScriptBytesIdenticalThroughOS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("argv marks are not expanded on Windows")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range argvMarkValues {
		t.Run(value, func(t *testing.T) {
			argv := []string{"sh", "-c", `exec "$0" -test.run=^TestArgvMarkEchoHelper$ -- "A"<secret:k>"B" <secret:k>`, self}
			got := runArgvMarkThroughOS(t, argv, value, "")
			want := []string{"A" + value + "B", value}
			if strings.Join(got, "\x01") != strings.Join(want, "\x01") {
				t.Fatalf("received % q\n    want % q", got, want)
			}
		})
	}
}

// argv[0] that starts with a dash or contains an equals sign must still be run
// as a program, not parsed as a shell option or assignment.
func TestArgvMarkArgv0RunsLiterallyThroughOS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("argv marks are not expanded on Windows")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"-argvhelper", "a=argvhelper"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Symlink(self, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			argv := []string{name, "-test.run=^TestArgvMarkEchoHelper$", "--", "<secret:k>"}
			got := runArgvMarkThroughOS(t, argv, "p w", dir)
			if strings.Join(got, "\x01") != "p w" {
				t.Fatalf("received % q", got)
			}
		})
	}
}

func TestShellScriptIndexSkipsLongOptions(t *testing.T) {
	if i, ok := shellScriptIndex([]string{"bash", "--norc", "-c", "echo <secret:a>"}); !ok || i != 3 {
		t.Fatalf("script index = %d, %v; want 3", i, ok)
	}
}
