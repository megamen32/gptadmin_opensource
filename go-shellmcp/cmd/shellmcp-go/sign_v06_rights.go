package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

func signV06Rights(command string, args []string) error {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	seedPath := fs.String("owner-seed-file", "", "private 0400 or 0600 file containing exactly 32 raw Ed25519 seed bytes")
	subject := fs.String("subject", "", "author Ed25519 public key (unpadded base64url)")
	version := fs.String("version", "", "decimal rights version; start at 1, then strictly increase")
	previous := fs.String("previous", "", "latest signed rights JSON file; required for every update and revocation")
	r := originalenvelope.Rights{Allow: []originalenvelope.Permission{}, EffectClasses: []string{}}
	fs.StringVar(&r.Domain, "domain", "", "trusted authority domain")
	fs.StringVar(&r.Executor, "executor", "", "target executor server ID")
	revoke := command == "revoke-v06-rights"
	if !revoke {
		fs.Func("allow", "explicit tool/action (repeatable); shell_exec/"+originalenvelope.NativeArgvPermission+" grants unrestricted literal argv", func(value string) error {
			tool, action, ok := strings.Cut(value, "/")
			if !ok {
				return errors.New("expected tool/action")
			}
			r.Allow = append(r.Allow, originalenvelope.Permission{Tool: tool, Action: action})
			return nil
		})
		fs.Func("effect-class", "explicit unknown, idempotent or transactional (repeatable); literal argv requires unknown", func(value string) error {
			r.EffectClasses = append(r.EffectClasses, value)
			return nil
		})
		fs.Func("not-after", "optional RFC3339 expiry; omit for no expiry", func(value string) error {
			t, err := time.Parse(time.RFC3339Nano, value)
			if err != nil {
				return err
			}
			t = t.UTC()
			r.NotAfter = &t
			return nil
		})
	}
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "%s writes only signed JSON to stdout. Save to a new file, separate from --previous.\n", command)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || *seedPath == "" || r.Domain == "" || r.Executor == "" || *subject == "" || *version == "" {
		fs.Usage()
		return errors.New("owner-seed-file, domain, executor, subject and version required; no positional arguments")
	}
	pub, err := base64.RawURLEncoding.Strict().DecodeString(*subject)
	if err != nil || len(pub) != ed25519.PublicKeySize || base64.RawURLEncoding.EncodeToString(pub) != *subject {
		return errors.New("invalid subject public key")
	}
	r.Subject = originalenvelope.PublicKey(pub)
	r.Version, err = strconv.ParseUint(*version, 10, 64)
	if err != nil || r.Version == 0 {
		return errors.New("version must be a positive decimal integer")
	}
	if !revoke && (len(r.Allow) == 0 || len(r.EffectClasses) == 0) {
		return errors.New("issue requires both --allow and --effect-class; grants replace prior rights")
	}
	var prior []byte
	if *previous != "" {
		f, err := os.Open(*previous)
		if err != nil {
			return err
		}
		defer f.Close()
		prior, err = io.ReadAll(io.LimitReader(f, operationwire.OriginalCommandMaxBytes+1))
		if err != nil {
			return err
		}
		if len(prior) == 0 {
			return errors.New("empty previous rights file")
		}
	}
	key, err := readV06OwnerKey(*seedPath)
	if err != nil {
		return err
	}
	defer clear(key)
	raw, err := signedV06JSON(key, r, prior)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(raw)
	return err
}

func signedV06JSON(key ed25519.PrivateKey, r originalenvelope.Rights, prior []byte) ([]byte, error) {
	anchor := originalenvelope.Anchor{Domain: r.Domain, Executor: r.Executor, Owner: originalenvelope.PublicKey(key.Public().(ed25519.PublicKey))}
	if prior == nil && (r.Version != 1 || len(r.Allow) == 0) {
		return nil, errors.New("--previous required except for initial issuance at version 1")
	}
	if prior != nil {
		old, err := originalenvelope.DecodeSignedRights(prior)
		if err != nil || !operationwire.OriginalCommandSizeAllowed(prior) || old.Record.Subject != r.Subject {
			return nil, errors.New("invalid previous rights or subject mismatch")
		}
		if _, err := originalenvelope.AuthenticateRights(anchor, old); err != nil {
			return nil, errors.New("previous rights do not authenticate for this owner, domain and executor")
		}
		if r.Version <= old.Record.Version {
			return nil, errors.New("version must exceed the authenticated previous version")
		}
	}
	message, err := originalenvelope.RightsSigningBytes(r)
	if err != nil {
		return nil, fmt.Errorf("invalid rights: %w", err)
	}
	raw, err := json.Marshal(originalenvelope.SignedRights{Record: r, Signature: ed25519.Sign(key, message)})
	if err != nil {
		return nil, err
	}
	if _, err := originalenvelope.NewNativeRightsCarry(anchor, r.Subject, raw); err != nil {
		return nil, fmt.Errorf("signed rights cannot be carried: %w", err)
	}
	return raw, nil
}
