// Package sequencecli provides the offline authority commands for Node and standalone use.
package sequencecli

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
)

const usage = `On an installed Linux Node, invoke each command as gptadmin-node sequence-authority ...
sequence-authority evidence CONFIG_DIR REGISTRY PHYSICAL_IDENTITY EXECUTABLE > EVIDENCE
sequence-authority bind BINDING AUTHOR_SEED > SIGNED_BINDING
sequence-authority collect CONFIG_DIR REGISTRY PHYSICAL_IDENTITY EXECUTABLE PLAN EXPIRES_AT > REQUEST
sequence-authority collect-renew CONFIG_DIR REGISTRY PHYSICAL_IDENTITY EXECUTABLE EXPIRES_AT > REQUEST
sequence-authority approve REQUEST INDEPENDENT_PLAN REVIEWER_SEED --approve-sha256 REQUEST_SHA256 > APPROVAL
sequence-authority issue REQUEST APPROVAL VERIFIER_SEED LEASE_SEED > BUNDLE
sequence-authority renew REQUEST APPROVAL SIGNED_MANIFEST LEASE_SEED > BUNDLE
sequence-authority publish BUNDLE

Use absolute file paths. EXECUTABLE is the installed Hub or Node, not this tool.
PHYSICAL_IDENTITY is shellmcp_identity.json. EXPIRES_AT is Unix seconds.
Pin the same independent raw Ed25519 public key at
/etc/gptadmin/sequence-v1/reviewer.pub on collector, reviewer and issuer. Seeds are raw 32-byte
root-only files. APPROVAL is the raw Ed25519 signature of the ASCII prefix
bezauthority/sequence-review/v1 then one NUL byte then the exact REQUEST bytes.
REQUEST JSON: Registration (SequenceRegistration), Manifest (SequenceManifest),
Executable, RegistryStateFile, BootID, IssuedAt, ExpiresAt (Unix seconds),
Previous (exact prior SequenceOwnerLease for renew, null for issue).
BINDING JSON: Subject, Client, Connection, Author (base64 public key), Target,
Machine. The author supplies the resulting signed object for Manifest.Bindings.
PLAN JSON: LocalRole, LocalPath, Verifier, LeaseKey (base64 public keys),
MaxManifestBytes, Inventory, Manifest. Inventory maps current, promotable,
recovery, rollback, offline_restore to arrays of {Path,Machine,ArtifactSHA256,
Isolated,optional NodeKeySHA256}; explicitly use [] for absent roles.
Manifest: Domain, RestoreEpoch, Generation, IssuedAt, ExpiresAt, Bindings, Owners.
Each owner adds Role, Reachable, OfferEnforced and IsolationEnforced to a path.
Use evidence to identify installed readers. Supply independently verified offer
and isolation results; collection cannot infer them. Collect rechecks the host.
Only the independent reviewer holding the exclusive deployment/restore fence
may approve. Compare REQUEST with host evidence and your own complete PLAN,
inspect the lease window and predecessor, then explicitly pass the reviewed
file's SHA-256 (lowercase hex). Keep the reviewer seed only on the reviewer.
Do not reformat REQUEST. collect-renew reads the live predecessor and installed
plan. Review again with the same independent plan; renew uses the signed
manifest returned by initial publish, not a verifier seed.
Precreate root-controlled /run/gptadmin/sequence-v1 and /etc/gptadmin/sequence-v1.
Stop the Hub for initial publish, then pass the printed path to the actual
gptadmin-hub or gptadmin-node provision-sequence command before startup.
Publish renewals early enough for the running reader to observe the overlap.`

func output(raw []byte, err error) error {
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(raw)
	return err
}

func Run(args []string) error {
	switch {
	case len(args) == 5 && args[0] == "evidence":
		return output(hub.SequenceHostEvidence(args[1], args[2], args[3], args[4]))
	case len(args) == 3 && args[0] == "bind":
		return output(hub.SignSequenceBinding(args[1], args[2]))
	case len(args) == 7 && args[0] == "collect" && args[5] != "", len(args) == 6 && args[0] == "collect-renew":
		expires, err := strconv.ParseInt(args[len(args)-1], 10, 64)
		if err != nil {
			return errors.New("expected lease expiry in Unix seconds")
		}
		var plan string
		if args[0] == "collect" {
			plan = args[5]
		}
		return output(hub.CollectSequenceRequest(args[1], args[2], args[3], args[4], plan, expires))
	case len(args) == 6 && args[0] == "approve" && args[4] == "--approve-sha256":
		return output(hub.ApproveSequenceRequest(args[1], args[2], args[3], args[5]))
	case len(args) == 5 && (args[0] == "issue" || args[0] == "renew"):
		return output(hub.IssueSequenceBundle(args[1], args[2], args[3], args[4], args[0] == "renew"))
	case len(args) == 2 && args[0] == "publish":
		path, err := hub.PublishSequenceBundle(args[1])
		if err != nil {
			return err
		}
		_, err = fmt.Println(path)
		return err
	case len(args) == 1 && args[0] == "--help":
		_, err := fmt.Println(usage)
		return err
	default:
		return errors.New(usage)
	}
}
