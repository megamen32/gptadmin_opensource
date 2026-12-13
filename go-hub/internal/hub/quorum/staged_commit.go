//go:build stagedcommit

package quorum

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/gofrs/flock"
)

var errStale = errors.New("ordered commit: stale generation")

func epochAt(path string) (uint64, error) {
	b, err := os.ReadFile(path + ".epoch")
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(string(b), 10, 64)
	if err != nil || n == 0 {
		return 0, errors.New("invalid writer generation")
	}
	return n, nil
}

func syncParent(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// Never lock the replaced inode. Transfer and publication share this lock.
func exclusive(path string, f func() error) error {
	lock := flock.New(path + ".commit.lock")
	if err := lock.Lock(); err != nil {
		return err
	}
	defer lock.Close()
	return f()
}

func publish(path string, expected uint64, target string, data []byte, base *[32]byte) error {
	return exclusive(path, func() error {
		n, err := epochAt(path)
		if err != nil {
			return err
		}
		if n != expected {
			return errStale
		}
		if base != nil {
			current, err := os.ReadFile(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if sha256.Sum256(current) != *base {
				return errors.New("ordered image changed")
			}
		}
		if err := writeOrderedImage(target, data); err != nil {
			return err
		}
		return syncParent(target)
	})
}

func advance(path string, expected uint64) error {
	if expected == ^uint64(0) {
		return errors.New("generation exhausted")
	}
	return publish(path, expected, path+".epoch", []byte(strconv.FormatUint(expected+1, 10)), nil)
}

func commitImage(path string, epoch uint64, base [32]byte, data []byte) error {
	return publish(path, epoch, path, data, &base)
}

// RunStagedWriter runs a single immutable-generation worker in the private fixture.
func RunStagedWriter(args []string, input io.Reader, slot string) error {
	if len(args) < 3 {
		return errors.New("expected action, path and generation")
	}
	path := args[1]
	n, err := strconv.ParseUint(args[2], 10, 64)
	if err != nil {
		return err
	}
	if args[0] == "advance" && slot == "controller" && len(args) == 3 {
		return advance(path, n)
	}
	if args[0] != "commit" || len(args) != 4 || slot != strconv.Itoa(int(n%2)) {
		return errors.New("wrong writer slot")
	}
	digest, err := hex.DecodeString(args[3])
	if err != nil || len(digest) != 32 {
		return errors.New("bad image digest")
	}
	data, err := io.ReadAll(input)
	if err != nil {
		return err
	}
	return commitImage(path, n, [32]byte(digest), data)
}

func orderedCommitter(path string, initial []byte) func([]byte) error {
	bin := os.Getenv("GPTADMIN_QA_COMMIT_BIN")
	if bin == "" {
		if _, err := os.Stat(path + ".epoch"); !errors.Is(err, os.ErrNotExist) {
			return func([]byte) error { return errors.New("missing staged writer binaries") }
		}
		return func(data []byte) error { return writeOrderedImage(path, data) }
	}
	base := sha256.Sum256(initial)
	return func(data []byte) error {
		for attempt := 0; attempt < 2; attempt++ {
			n, err := epochAt(path)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			cmd := exec.CommandContext(ctx, filepath.Join(bin, fmt.Sprintf("writer-%d", n%2)), "commit", path, strconv.FormatUint(n, 10), hex.EncodeToString(base[:]))
			cmd.Stdin = bytes.NewReader(data)
			cmd.Stderr = os.Stderr
			err = cmd.Run()
			cancel()
			if err == nil {
				base = sha256.Sum256(data)
				return nil
			}
			// A lost ACK is not permission to replay. Resolve against the durable image.
			var changed bool
			check := exclusive(path, func() error {
				current, e := os.ReadFile(path)
				if e != nil && !errors.Is(e, os.ErrNotExist) {
					return e
				}
				if bytes.Equal(current, data) {
					return syncParent(path)
				}
				now, e := epochAt(path)
				if e != nil {
					return e
				}
				if now != n && sha256.Sum256(current) == base {
					changed = true
					return nil
				}
				return err
			})
			if check != nil {
				return check
			}
			if !changed {
				if cmd.ProcessState != nil && cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL {
					fmt.Fprintln(os.Stderr, "recovered committed image after SIGKILL")
				}
				base = sha256.Sum256(data)
				return nil
			}
		}
		return errStale
	}
}
