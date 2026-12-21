# Ordered standalone caller v1

Offline, sign a complete roster with the pinned owner's raw 32-byte seed
(caller-owned, mode 0400 or 0600). Use a fresh coordinator key distinct from
the owner and the legacy request signer. Repeat `--coordinator` for each member.

```sh
shellmcp-go sign-roster --owner-seed-file ./owner.seed \
  --owner "$OWNER" --executor "$EXECUTOR" --version 1 --silence-seconds 30 \
  --coordinator "primary,0,$PRIMARY_PUBLIC_BASE64URL" \
  --coordinator "backup,1,$BACKUP_PUBLIC_BASE64URL"
```

Put stdout under `roster` alongside the existing signed `policy` in the
standalone signed state file. Omit `fence`. Pin the IDs in `coordinators`;
keep `legacy_coordinator` pinned. Lower priority wins, then lexical ID.
Increase the version for each change. Use `--revoke-all` instead of all
coordinator flags to revoke the roster. The Go equivalent is `SignRoster`.

Import `github.com/megamen32/gptadmin/go-shellmcp/sdk/ordered/v1` as `ordered`.
Use a context with a deadline and the authenticated HTTPS origin for this
executor. Set `RootCAs` for a private CA. The caller needs no owner secret.

```go
c, err := ordered.NewClient(ordered.Config{
    Origin: origin, Owner: owner, Executor: executor, Subject: subject,
    Coordinator: "primary", RosterVersion: 1,
    LegacyKey: legacyPrivate, CoordinatorKey: primaryPrivate,
})
if err != nil { return err }
op := ordered.NewOperation(0) // persist before sending a non-repeatable command
result, err := c.Exec(ctx, op, ordered.Command{Argv: []string{"pwd"}})
if err != nil { return err }
defer result.Response.Body.Close()
// Inspect HTTP status and shell returncode. Retain result.Operation.
```

For a new file operation use `c.Replace(ctx, op, ordered.Replacement{Path: path,
ExpectedSHA256: currentHexDigest, Data: data})`. For an uncertain outcome use
`c.CheckReplacement` with the returned operation and identical file input;
`unknown` is not proof of failure. Never reuse an ID for a different effect.

Only an explicit stale-coordinator 409 over verified TLS permits re-signing
(at most twice, same ID). The loopback HTTP executor has no authenticated
response: use an independently trusted epoch there; conflicts are returned
directly. A transport error or any other conflict never triggers a resubmission.
