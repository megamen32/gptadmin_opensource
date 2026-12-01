# File sharing

Use the Hub's `file_share` tool to issue resumable HTTPS bearer links for an enrolled Node. Look up the exact schema with `schema({target:'hub',tool:'file_share'})` and the examples in the deployment catalog's `files` intent. A caller needs `file_share` and the corresponding `file_transfer` permission on the target and path. The owner checks the executor's roots or the caller profile's configured roots.

- Push a local file using `file_share({action:'upload_url',target:'file:node-44',path:'/srv/files/report.bin'})`. Run the returned `next_step` from the directory containing the local file. It uses `curl --upload-file ./report.bin URL`.
- Pull a file using `file_share({action:'download_url',target:'file:node-100',path:'/srv/files/report.bin'})`. Run the returned `next_step`. It uses `curl -fL -C - -o ./report.bin URL`.
- For an interrupted upload, run `curl -I URL`, read `Upload-Offset`, then add `-C OFFSET` to the upload command. Retain the original local file until the returned SHA-256 matches it. The executor writes to a staging file in the destination directory and publishes the file atomically when all bytes arrive. Set `overwrite:true` to allow replacement.
- Use `file_share({action:'list'})` to find your grants and `file_share({action:'revoke',id:ID})` to withdraw a link. Upload and download URLs default to 3600 seconds. The `create` alias defaults to 86400 seconds.

Set an HTTPS `HUB_PUBLIC_URL` or `PUBLIC_ORIGIN` on each Node issuing links. Configure its ingress to pass PUT, GET and HEAD for `/_file-share/`, stream requests and responses, and omit capability paths from access logs. A grant's URL carries its bearer secret. Upload resumption requires the owning process and its staging file.

For local HTTPS verification with isolated Node processes:

```bash
(cd go-hub && go build -o ../.tmp/e2e-bin/gptadmin-node ./cmd/gptadmin-node)
python3 tests/e2e/node/peer_run.py .tmp/e2e-bin/gptadmin-node --protocol mcp --file-share --share-bytes 1610612736
```

Rollback by restoring the previous Node binary and ingress routing. The previous binary does not serve these bearer URLs. Existing MCP `file_transfer` remains available for bounded private transfers.

## Copy between nodes

Call the Hub tool with both file targets and their absolute paths.

```javascript
fleet_transfer({
  source: "file:node-100",
  source_path: "/srv/files/report.bin",
  destination: "file:node-44",
  destination_path: "/srv/files/report.bin"
})
```

Both targets must allow the caller's corresponding `file_transfer` action.
When both advertise `file_stream_version: 1`, the destination pulls from the
source using an authenticated HTTP Range request. The source lease binds the
original caller credential, and the destination publishes only after SHA-256
verification. For a remote destination, its configured public Hub origin or
enrolled writer origin must reach the coordinator's HTTPS ingress.

After `status: interrupted`, repeat the same call with the returned
`resume_id`. The destination resumes from its staged `received` byte count.
The copy leases last 15 minutes. Transfer interruption is resumable while
the destination process retains its staging file. A successful receipt reports
`path: node_stream`, `status: completed`, and `verified: true`.

When either peer lacks stream support, compatible legacy file transfers use
`path: hub_relay` and include the applicable size limit. A stream failure
returns an error or resume receipt along the streaming path.

Add `--share-copy` to the local acceptance command to include a copy that
disconnects the source stream near its midpoint and verifies the resumed
destination.
