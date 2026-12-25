package server

import "fmt"

// VersionRequested recognizes a question about the program itself. Only the
// first argument counts: other commands have a --version option of their own.
func VersionRequested(args []string) bool {
	return len(args) > 0 && (args[0] == "--version" || args[0] == "-version" || args[0] == "version")
}

// VersionLine is one stable line: program, build number, commit.
func VersionLine(program string) string {
	return fmt.Sprintf("%s build %d commit %s", program, parseBuildVersion(BuildVersion), GitCommit)
}
