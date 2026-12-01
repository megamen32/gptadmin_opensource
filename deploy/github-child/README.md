# GitHub stdio child on node-100

The child uses the official github/github-mcp-server binary at
`/home/admin/bin/github-mcp-server`. The launcher selects the repos,
pull_requests, issues and actions toolsets with upstream read-only mode.

At rollout, install the launcher from this directory:

```sh
install -m 0755 launcher.py /home/admin/bin/gptadmin-github-child
```

Pass the contents of register.json to `mcp_manage` on
`control:admin-node-100`. The supervisor persists the declaration.
With no token, `github_setup` returns the setup instructions.

1. Call `hub.secret_request` with label "GitHub read token",
   env_name "GITHUB_PERSONAL_ACCESS_TOKEN", single_use true and ttl_seconds 3600.
   Send the input_url to the owner for browser entry. A fine-grained GitHub token
   needs access to the intended repositories and read permission for Contents,
   Pull requests, Issues and Actions.
2. Under the same GPTAdmin caller, check `hub.secret_status` with the returned
   secret_ref. After submission, call `shell_exec` on
   `shell:admin-node-100` with these arguments, substituting the opaque ref:

   ```json
   {
     "cmd": "/home/admin/bin/gptadmin-github-child --store-token",
     "secret_env": {"GITHUB_PERSONAL_ACCESS_TOKEN": "<secret_ref>"}
   }
   ```

   The job saves the token in a mode-0600 file for subsequent starts.
3. Call `mcp_manage` on the control target with
   `{"action":"restart","ref":"GitHub"}`. Verify through GPTAdmin:

   ```js
   return await mcp.call("mcp:shell:admin-node-100:GitHub", "get_file_contents",
     {owner: "megamen32", repo: "gptadmin", path: "VERSION"})
   ```

A private file response confirms the token and the caller's routing.
