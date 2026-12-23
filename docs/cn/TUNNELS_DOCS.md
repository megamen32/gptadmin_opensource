# 隧道

如果没有自己的域名，可在 `bezhands setup` 中选择 **FRP** 获取公网 HTTPS 地址。静默安装默认使用 FRP，不会默认使用 `cloudflared` 或 `ngrok`。如果只有本机客户端需要连接，请指定 `--tunnel none`。

运行 `bezhands status` 查看 Server 地址。如果无法访问，请检查 `bezhands tunnel status` 和 `bezhands tunnel logs`。独立部署时，在 Server 的公网地址后添加 `/mcp`。对于共享的 ChatGPT/Codex 连接，即使 FRP 地址发生变化，也请继续使用 `https://mcp.bezrabotnyi.com/mcp`。

## 谁能读取 Web MCP 流量？

使用托管 FRP 服务时，客户端的 TLS 连接在服务商的公网 HTTPS 代理处终止。FRP 客户端与中继服务器另建一条 TLS 连接，并通过 HTTP 将请求转发给本机的 Server。这两条加密连接并不提供从客户端到 Server 的端到端加密。

客户端、HTTPS 代理运营方和 Server 都能读取普通 MCP 请求和响应，包括授权请求头、工具参数和执行结果。提供隧道本身不会赋予运营方任何 Server 角色。

## 在自己的服务器上终止 TLS

如果不希望第三方 HTTPS 代理读取 Web MCP 内容，请将域名直接指向自己控制的服务器。在该服务器上为反向代理配置有效证书，通过 HTTP 将请求转发到 `127.0.0.1` 上的 Server 监听端口。安装时选择**手动配置**，输入公网 HTTPS 地址，例如 `https://hub.example.com`。此时自己的代理和 Server 都能读取流量。仅使用自有域名并不会改变 TLS 的终止位置。

## HPKE 直连是独立模式

对于已配对的节点，Mesh SDK 的 `PrivateStdio` 和 `GrantPrivateDirect` 使用单独固定的对端密钥，在调用方与接收方之间加密 MCP 消息。中继可以看到路由元数据，但无法读取加密的消息内容。Web MCP 客户端通过 HTTPS 地址连接时不会自动启用此模式。

另请参阅：[入门指南](./GETTING_STARTED.md)和[安全性](./SECURITY_DOCS.md)。
