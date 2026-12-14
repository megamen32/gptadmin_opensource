package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const version = "1.4.1"
const limit = 128 << 20

type distribution struct{ target, digest string }

var distributions = map[string]distribution{
	"darwin/arm64":  {"aarch64-apple-darwin", "2954c39e95c9091092f3a7422be3c996cb272022dcc4e1bbe4ebb2263f61c038"},
	"darwin/amd64":  {"x86_64-apple-darwin", "d8d0b4705f353ac666c4ce775c72d2d196c16d63514aa75a36b6a903b9f77710"},
	"windows/arm64": {"aarch64-pc-windows-msvc", "7e8962f55c58cd52e21363bd3b45cf41073bdc53f80df59ce340a3d8c6e6c1b2"},
	"windows/amd64": {"x86_64-pc-windows-msvc", "6eedf935ad62b73bd8fe2ce029d870694455f9a0b26bc5a548d4e0eebf8a0f7d"},
	"linux/arm64":   {"aarch64-unknown-linux-gnu", "f249f9fe0ed4018eca51803b10d59a97daf9187c18c86d6b7d395b39f7dadc06"},
	"linux/amd64":   {"x86_64-unknown-linux-gnu", "c23fe4e4bcc59dc3775482a623c73c7984c62b2f8dd0ffdec0a92e6bebff6605"},
}

type result struct {
	Provider  string   `json:"provider"`
	Slot      string   `json:"slot"`
	Version   string   `json:"version"`
	Command   string   `json:"command,omitempty"`
	Args      []string `json:"args,omitempty"`
	Readiness string   `json:"readiness"`
	Reason    string   `json:"reason"`
}

func resultFor(path, state, reason string) result {
	r := result{Provider: "vercel-labs/agent-desktop", Slot: "computer_use", Version: version, Readiness: state, Reason: reason}
	if path != "" {
		r.Command = path
		r.Args = []string{"mcp"}
	}
	return r
}

type status struct {
	OK      bool   `json:"ok"`
	Command string `json:"command"`
	Data    struct {
		Version     string `json:"version"`
		Permissions map[string]struct {
			State string `json:"state"`
		} `json:"permissions"`
		Surfaces []string `json:"supported_surfaces"`
	} `json:"data"`
}

func readiness(s status) (string, string) {
	if !s.OK || s.Command != "status" || s.Data.Version != version {
		return "unavailable", "Provider status is invalid or version does not match."
	}
	access, ok := s.Data.Permissions["accessibility"]
	if !ok {
		return "unavailable", "Accessibility status is missing."
	}
	if access.State == "denied" {
		return "permission-required", "Accessibility permission is denied; grant it manually through the operating system."
	}
	if access.State != "granted" && access.State != "not_required" {
		return "unavailable", "Accessibility permission state is unknown."
	}
	if len(s.Data.Surfaces) == 0 {
		return "unavailable", "No accessibility surfaces are available in this session."
	}
	return "ready", "Accessibility is available; no permissions were requested."
}

func probe(path string) result {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "status")
	out, err := cmd.Output()
	if err != nil || len(out) > 1<<20 {
		return resultFor(path, "unavailable", "Provider status could not be read; install it and check the desktop session.")
	}
	var s status
	if json.Unmarshal(out, &s) != nil {
		return resultFor(path, "unavailable", "Provider returned invalid status JSON.")
	}
	state, reason := readiness(s)
	return resultFor(path, state, reason)
}

func download(d distribution) ([]byte, error) {
	url := "https://github.com/vercel-labs/agent-desktop/releases/download/v" + version + "/agent-desktop-v" + version + "-" + d.target + ".tar.gz"
	client := &http.Client{Timeout: 2 * time.Minute}
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("archive exceeds size limit")
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != d.digest {
		return nil, errors.New("release checksum mismatch")
	}
	return data, nil
}

func executables(data []byte, names []string) (map[string][]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	found := make(map[string][]byte)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		name := filepath.Base(h.Name)
		wanted := false
		for _, expected := range names {
			if name == expected {
				wanted = true
			}
		}
		if h.Typeflag != tar.TypeReg || !wanted {
			continue
		}
		if found[name] != nil || h.Size < 1 || h.Size > limit {
			return nil, errors.New("invalid executable in archive")
		}
		found[name], err = io.ReadAll(io.LimitReader(tr, limit+1))
		if err != nil {
			return nil, err
		}
	}
	if len(found) != len(names) {
		return nil, errors.New("release executable missing")
	}
	return found, nil
}

func prepare(path string, d distribution) error {
	data, err := download(d)
	if err != nil {
		return err
	}
	names := []string{filepath.Base(path)}
	switch runtime.GOOS {
	case "linux":
		names = append(names, "agent-desktop-linux-clipboard-owner")
	case "darwin":
		names = append(names, "agent-desktop-macos-helper")
	}
	binaries, err := executables(data, names)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	for _, name := range names {
		file := filepath.Join(filepath.Dir(path), name)
		binary := binaries[name]
		existing, err := os.ReadFile(file)
		if err == nil {
			if bytes.Equal(existing, binary) {
				continue
			}
			return fmt.Errorf("existing %s differs; refusing to replace it", name)
		}
		if !os.IsNotExist(err) {
			return err
		}
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
		if err != nil {
			return err
		}
		_, err = f.Write(binary)
		closeErr := f.Close()
		if err != nil {
			os.Remove(file)
			return err
		}
		if closeErr != nil {
			os.Remove(file)
			return closeErr
		}
	}
	return nil
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: adapter prepare|probe --prefix PATH [--disabled]")
		os.Exit(2)
	}
	action := os.Args[1]
	flags := flag.NewFlagSet(action, flag.ExitOnError)
	prefix := flags.String("prefix", "", "installation directory")
	disabled := flags.Bool("disabled", false, "do not install or probe")
	flags.Parse(os.Args[2:])
	if (action != "prepare" && action != "probe") || *prefix == "" || flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "invalid command or prefix")
		os.Exit(2)
	}
	path, err := filepath.Abs(*prefix)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	name := "agent-desktop"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path = filepath.Join(path, name)
	d, supported := distributions[runtime.GOOS+"/"+runtime.GOARCH]
	var r result
	switch {
	case *disabled:
		r = resultFor("", "unavailable", "Provider explicitly disabled.")
	case !supported:
		r = resultFor("", "unavailable", "Operating system or architecture is unsupported.")
	case action == "probe":
		r = probe(path)
	default:
		err := prepare(path, d)
		if err != nil {
			r = resultFor("", "unavailable", "Preparation failed: "+strings.TrimSpace(err.Error()))
		} else {
			r = resultFor(path, "unavailable", "Prepared; run probe in the target desktop session.")
		}
	}
	json.NewEncoder(os.Stdout).Encode(r)
}
