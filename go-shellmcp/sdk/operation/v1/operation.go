// Package operation authors bound native shell calls. It neither provisions
// a binding nor installs rights. Use one durable directory across all Hubs.
package operation

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

var (
	ErrCheckRequired = errors.New("operation may have executed: check the original receipt")
	ErrCompleted     = errors.New("operation completed: request a new operation explicitly")
	ErrStale         = errors.New("operation no longer current for this author and command")
)

// Identity is stable across endpoint, OAuth grant and binding rotations.
// Executor is the signed physical server ID, not the Hub's routing alias.
type Identity struct {
	Domain, Executor string
	Author           [ed25519.PublicKeySize]byte
}

// Ref contains no command text, signatures, credentials or grant information.
type Ref struct {
	Identity
	ID, CommandHash string
	Sequence        uint64
}

type Client struct {
	identity Identity
	signer   crypto.Signer
	path     string
	carry    *originalenvelope.NativeRightsCarry
}

// Open requires a caller-managed private, persistent directory and an existing
// Ed25519 author. Preserve the directory even when replacing the transport.
func Open(directory, domain, executor string, signer crypto.Signer) (*Client, error) {
	if signer == nil {
		return nil, errors.New("missing operation signer")
	}
	if key, ok := signer.(ed25519.PrivateKey); ok && len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid operation key")
	}
	pub, ok := signer.Public().(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return nil, errors.New("operation signer must be Ed25519")
	}
	identity := Identity{domain, executor, [32]byte(pub)}
	path, err := journalPath(directory, identity)
	if err != nil {
		return nil, err
	}
	return &Client{identity: identity, signer: signer, path: path}, nil
}

// WithRights returns a client sharing the operation journal. Prepare and
// NewOperation carry the owner-signed JSON accepted by install-v06-rights.
// The executor independently verifies it against its own pinned owner.
func (c *Client) WithRights(owner ed25519.PublicKey, signedRights []byte) (*Client, error) {
	if c == nil || len(owner) != ed25519.PublicKeySize {
		return nil, errors.New("missing client or invalid owner key")
	}
	i := c.identity
	anchor := originalenvelope.Anchor{Domain: i.Domain, Executor: i.Executor, Owner: originalenvelope.PublicKey(owner)}
	carry, err := originalenvelope.NewNativeRightsCarry(anchor, i.Author, signedRights)
	if err != nil {
		return nil, err
	}
	bound := *c
	bound.carry = carry
	return &bound, nil
}

// Operation is a prepared, not yet necessarily dispatched, signed request.
type Operation struct {
	client   *Client
	ref      Ref
	original []byte
}

func (o Operation) Ref() Ref { return o.ref }

// Lookup recovers an existing reference without allocating, signing or sending.
// ErrCheckRequired and ErrCompleted both return the corresponding valid Ref.
func (c *Client) Lookup(argv []string) (Ref, error) {
	i := c.identity
	hash, err := originalenvelope.NativeCommandHash(i.Domain, i.Executor, i.Author, argv)
	if err != nil {
		return Ref{}, err
	}
	key := hex.EncodeToString(hash[:])
	var ref Ref
	err = c.update(func(j *journal) (bool, error) {
		r, ok := j.Entries[key]
		if !ok {
			return false, ErrStale
		}
		ref = r.ref(i, key)
		switch r.State {
		case pending:
			return false, ErrCheckRequired
		case completed:
			return false, ErrCompleted
		default:
			return false, nil
		}
	})
	return ref, err
}

// Prepare resumes the current operation for identical literal argv, allocating
// only on first use. After restart this also recovers the Ref needed for Check.
func (c *Client) Prepare(argv []string) (Operation, error) {
	return c.prepare(slices.Clone(argv), nil)
}

// NewOperation starts a distinct execution of the same command after a known
// outcome. The previous Ref fences concurrent or repeated requests for a new ID.
func (c *Client) NewOperation(previous Ref, argv []string) (Operation, error) {
	return c.prepare(slices.Clone(argv), &previous)
}

func (c *Client) prepare(argv []string, previous *Ref) (Operation, error) {
	i := c.identity
	hash, err := originalenvelope.NativeCommandHash(i.Domain, i.Executor, i.Author, argv)
	if err != nil {
		return Operation{}, err
	}
	key := hex.EncodeToString(hash[:])
	var op Operation
	err = c.update(func(j *journal) (bool, error) {
		entry, exists := j.Entries[key]
		if previous != nil {
			if !exists || entry.ref(i, key) != *previous {
				return false, ErrStale
			}
			if entry.State != completed {
				return false, ErrCheckRequired
			}
		}
		allocate := !exists || previous != nil
		if allocate {
			if j.Last == ^uint64(0) {
				return false, errors.New("operation sequence exhausted")
			}
			var id [16]byte
			rand.Read(id[:])
			j.Last++
			entry = record{ID: id, Sequence: j.Last, State: ready}
			j.Entries[key] = entry
		}
		original, err := originalenvelope.SignNativeWithRights(c.signer, i.Domain, i.Executor, i.Author, argv, entry.ID, entry.Sequence, c.carry)
		op = Operation{c, entry.ref(i, key), original}
		return allocate, err
	})
	if err != nil {
		return Operation{}, err
	}
	return op, nil
}

// Send receives exactly one tools/call params object. It must not retry.
type Send func(context.Context, map[string]any) (map[string]any, error)

// Dispatch reserves the attempt durably before handing bytes to the transport.
// A reply is returned intact; only Check can classify its receipt. Supply the
// current provisioned selector and, only if explicitly approved, approval ID.
func (o Operation) Dispatch(ctx context.Context, selector, approvalID string, send Send) (map[string]any, error) {
	if o.client == nil || send == nil || !operationwire.Digest(selector) {
		return nil, errors.New("missing operation, transport or provisioned binding digest")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := o.client.transition(o.ref, ready, pending, 0); err != nil {
		return nil, err
	}
	args := map[string]any{"original_b64": base64.StdEncoding.EncodeToString(o.original)}
	if approvalID != "" {
		args["approval_id"] = approvalID
	}
	result, err := send(ctx, map[string]any{
		"name":      "shell_exec",
		"arguments": map[string]any{"com.gptadmin/boundSequencedArguments": args},
		"_meta": map[string]any{
			"com.gptadmin/operationID":              o.ref.ID,
			"com.gptadmin/operationSequence":        strconv.FormatUint(o.ref.Sequence, 10),
			"com.gptadmin/sequenceAdmissionBinding": selector,
		},
	})
	if err != nil {
		return result, fmt.Errorf("%w: %w", ErrCheckRequired, err)
	}
	return result, nil
}

type Outcome uint8

const (
	Unknown Outcome = iota
	Terminal
	NotExecuted
)

// Check uses the application's authenticated read-only receipt verifier for
// this exact Ref. Missing, expired, in-flight and ambiguous are all Unknown.
// Only conclusive non-execution allows another dispatch of the SAME operation.
func (c *Client) Check(ctx context.Context, ref Ref, verify func(context.Context, Ref) (Outcome, error)) error {
	if verify == nil || ref.Identity != c.identity {
		return ErrStale
	}
	attempt, err := c.transition(ref, pending, pending, 0)
	if err != nil {
		return err
	}
	outcome, err := verify(ctx, ref)
	if err != nil {
		return errors.Join(ErrCheckRequired, err)
	}
	switch outcome {
	case Terminal:
		_, err = c.transition(ref, pending, completed, attempt)
	case NotExecuted:
		_, err = c.transition(ref, pending, ready, attempt)
	default:
		return ErrCheckRequired
	}
	return err
}
