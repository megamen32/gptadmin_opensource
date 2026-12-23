# BezHands

**macOS（Intel 和 Apple Silicon）：** [下载 DMG](https://became.bezrabotnyi.com/download/macos/bezhands-macos.dmg) · [SHA-256](https://became.bezrabotnyi.com/download/macos/bezhands-macos.dmg.sha256)。此版本未经 Developer ID 签名或 Apple 公证。请核对校验值。如果提示无法识别开发者，请尝试打开后前往“系统设置 → 隐私与安全性 → 仍要打开”。

[English](README.md) · [Русский](README.ru.md) · [文档](docs/cn/GETTING_STARTED.md) · [组件](docs/ECOSYSTEM.md)

![AI 客户端通过 BezHands Server 连接已批准设备上的 Client](docs/assets/client-hub-machine.svg)

BezHands Server检查权限，并将请求路由到获准设备上的 BezHands Client。Full 同时包含 Server 和 Client。这里的 Client 是执行器，不是 AI 的 MCP 客户端。

- 连接 Claude 等 MCP 客户端；Custom GPT 使用独立的 Action。
- 在批准的设备上运行命令并查看结果。
- 管理权限并连接其他 MCP 服务。

## 自托管与信任边界

BezHands 从一开始便以自托管为设计目标。Server 由安装者管理。项目提供的 FRP 隧道是可选的便利服务，用户也可以选择自行管理的域名。提供网络传输本身不应授予管理权限或执行权限。

可独立审查[公开发布的构建产物](https://github.com/megamen32/gptadmin_opensource/releases)和[安全模型](docs/cn/SECURITY_DOCS.md)。核心自托管不意味着每个可选集成或下载渠道都不依赖外部服务。完整的运行时依赖和信任边界需要针对具体版本进行验证。

## 安装

Linux 或 macOS：首次安装会打开完整节点的交互式设置。再次运行会更新已有安装。

```bash
curl -s https://became.bezrabotnyi.com/install.sh | bash
```

Windows PowerShell：

```powershell
iwr -UseBasicParsing https://became.bezrabotnyi.com/install_win.ps1 | iex
```

[Windows 安装程序](https://became.bezrabotnyi.com/download/windows/bezhands-setup.exe)（[SHA-256](https://became.bezrabotnyi.com/download/windows/bezhands-setup.exe.sha256)） · [安装独立 Client](docs/cn/SHELLMCP.md)

如果网站无法访问，可从 GitHub 下载 [Linux/macOS](https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/deploy/install.sh) 或 [Windows](https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/deploy/install_win.ps1) 安装脚本。两个脚本都会选择版本号最高的完整稳定版，并在安装前校验软件包的 SHA-256。

## 开始使用

1. 完成设置并保存 Server 的公开 HTTPS 地址。
2. 将 MCP 客户端连接到以 `/mcp` 结尾的地址，登录并检查可用工具。Custom GPT Action 导入 `/actions/openapi.yaml`。
3. 核对设备指纹并批准，然后请求运行 Unix 命令 `pwd`。结果应显示当前工作目录。

默认使用 [Ordered Mesh](docs/ORDERED_MESH.md)；网络分区时不保证只有一个写入者。[Raft 法定人数](docs/QUORUM_FAILOVER.md)是独立选项。另请参阅[适配器](docs/cn/ADAPTERS.md)和[安全](docs/cn/SECURITY_DOCS.md)。
