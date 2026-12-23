# Tunnels

For a public HTTPS address without your own domain, choose **FRP** in `bezhands setup`. Silent setup defaults to FRP. Neither `cloudflared` nor `ngrok` is the default. For local clients only, choose `--tunnel none`.

Run `bezhands status` to find the Server URL. If it is unreachable, check `bezhands tunnel status` and `bezhands tunnel logs`. For a standalone Server, append `/mcp` to its public origin. For the shared ChatGPT/Codex connector, keep `https://mcp.bezrabotnyi.com/mcp` even when the underlying FRP address changes.

## Who can read web MCP traffic?

With hosted FRP, the client's TLS connection ends at the provider's public HTTPS proxy. The FRP client uses a separate TLS connection to the relay and forwards HTTP to the local Server. These two encrypted connections do not give the client end-to-end encryption to the Server.

The client, the operator of the HTTPS proxy and the Server can read ordinary MCP requests and responses, including authorization headers, tool arguments and results. Providing the tunnel does not itself grant a Server role.

## Terminate TLS on your own server

To keep web MCP content off a third-party proxy, point your domain directly at a server you control. Configure a reverse proxy there with a valid certificate and forward requests to the Server over loopback HTTP on its configured port. In setup, choose **manual** and enter the public HTTPS URL, for example `https://hub.example.com`. The proxy and Server can both read the traffic. A custom domain alone does not change who terminates TLS.

## Direct HPKE is a separate mode

For paired peers, the Mesh SDK's `PrivateStdio` and `GrantPrivateDirect` use separately pinned keys to encrypt MCP messages between the caller and receiver. Relays can see routing metadata but cannot read the encrypted payload. Connecting a web MCP client to an HTTPS URL does not enable this mode.

See [Getting started](./GETTING_STARTED.md), [Security](./SECURITY_DOCS.md) and [Ingress adapters](./INGRESS_ADAPTERS.md).
