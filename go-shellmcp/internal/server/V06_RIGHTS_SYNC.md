# Signed rights over MeshD (Linux, opt-in)

Set `SHELLMCP_V06_AUTHORITY_ANCHOR` independently on each executor (same domain and owner public key, each with its own executor ID). Set `SHELLMCP_V06_RIGHTS_SYNC` to an absolute private JSON file in that executor's identity directory. Leave it unset to disable sync. The configuration and export files require mode `0600`, identity and service socket directories `0700`. Run MeshD as the same user and register `bezhands-rights-v1` to the dedicated service socket, separate from original-command delivery.

Example for a node that pulls its own decisions from A and serves B's decisions to B. Replace the example IDs with the exact MeshD node IDs and the recipient with B's executor ID. Configure B to pull from this node. Never put keys or unsigned policy in an export.

```json
{
  "meshd_socket": "/run/user/1000/meshd.sock",
  "service_socket": "/run/user/1000/executor/rights.sock",
  "interval_seconds": 30,
  "peers": {
    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": {"pull": true},
    "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb": {
      "recipient": "executor-b",
      "export": "/var/lib/executor/identity/rights-for-b.json"
    }
  }
}
```

Atomically replace the export with a JSON array of complete owner-signed `SignedRights` objects in the same encoding as offline installation. Keep one latest record per subject, including explicit higher-version revocations (empty permissions). Removing a record does **not** revoke it. Keep revocations available across disconnects. Files are reread on contact; routing changes require restart.

Pull starts at startup and repeats after each attempt (1–3600 seconds, up to 32 configured peers). The peer learns the recipient's subject public keys, versions and signing-byte digests. Each bounded exchange covers at most 128 subjects, four changed signed records per page, up to 1 MiB per export. Equal-version signed divergence fences the local subject until a higher signed version arrives. No Hub, operation, subject participation or signing key is required for delivery. A disconnected executor can only learn a new revocation after successful contact.
