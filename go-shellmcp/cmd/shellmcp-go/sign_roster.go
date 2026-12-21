package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"strconv"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/sdk/ordered/v1"
)

func signRoster(args []string) error {
	fs := flag.NewFlagSet("sign-roster", flag.ContinueOnError)
	seed := fs.String("owner-seed-file", "", "private 0400 or 0600 file containing 32 raw Ed25519 seed bytes")
	r := ordered.Roster{Coordinators: []ordered.Coordinator{}}
	fs.StringVar(&r.Owner, "owner", "", "pinned owner ID")
	fs.StringVar(&r.Executor, "executor", "", "pinned executor server ID")
	fs.Uint64Var(&r.Version, "version", 0, "positive roster version; strictly increase on replacement")
	fs.Uint64Var(&r.SilenceSeconds, "silence-seconds", 0, "positive failover delay in seconds")
	revoke := fs.Bool("revoke-all", false, "explicitly sign an empty roster")
	fs.Func("coordinator", "ID,priority,public-key (repeatable; lower priority first; unpadded base64url Ed25519 key distinct from legacy key)", func(value string) error {
		id, rest, _ := strings.Cut(value, ",")
		rank, encoded, _ := strings.Cut(rest, ",")
		priority, err := strconv.ParseUint(rank, 10, 32)
		if err != nil {
			return errors.New("expected ID,decimal-priority,public-key")
		}
		key, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
		if err != nil || len(key) != ed25519.PublicKeySize || base64.RawURLEncoding.EncodeToString(key) != encoded {
			return errors.New("invalid coordinator public key")
		}
		r.Coordinators = append(r.Coordinators, ordered.Coordinator{ID: id, Priority: uint32(priority), PublicKey: key})
		return nil
	})
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || *seed == "" || *revoke != (len(r.Coordinators) == 0) {
		fs.Usage()
		return errors.New("provide owner seed and either coordinators or --revoke-all; no positional arguments")
	}
	key, err := readV06OwnerKey(*seed)
	if err != nil {
		return err
	}
	defer clear(key)
	signed, err := ordered.SignRoster(r, key)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(signed)
}
