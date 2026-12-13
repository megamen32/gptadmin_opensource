# BezHands (ранее GPTAdmin)

[English](README.md) · [简体中文](README.zh.md) · [Документация](docs/ru/GETTING_STARTED.md) · [Компоненты](docs/ECOSYSTEM.md)

![ИИ-клиент подключается через BezHands Server к Client на разрешённой машине](docs/assets/client-hub-machine.svg)

BezHands Server (Hub) проверяет доступ и направляет запросы к BezHands Client (Shell MCP) на разрешённой машине. Node объединяет Server и Client. Здесь Client — исполнитель, а не MCP-клиент ИИ.

- Подключайте Claude и другие MCP-клиенты; для Custom GPT доступно отдельное Action.
- Запускайте команды на одобренных устройствах и получайте результат.
- Управляйте доступом и подключайте другие MCP-сервисы.

## Установка

Linux или macOS: при первой установке откроется настройка полного узла. Повторный запуск обновит установленную версию.

```bash
curl -s https://became.bezrabotnyi.com/install.sh | bash
```

Windows PowerShell:

```powershell
iwr -UseBasicParsing https://became.bezrabotnyi.com/install_win.ps1 | iex
```

[Установщик Windows](https://github.com/megamen32/gptadmin_opensource/releases/download/v1246/gptadmin-setup.exe) · [Установка отдельного ShellMCP](docs/ru/SHELLMCP.md)

## Начало работы

1. Завершите настройку и сохраните публичный HTTPS-адрес Hub.
2. Подключите MCP-клиент к адресу с `/mcp`, войдите и проверьте доступные инструменты. Custom GPT Action импортирует `/actions/openapi.yaml`.
3. Подтвердите устройство по отпечатку и запросите безопасную команду, например `pwd` на Unix. В ответе должен быть путь к текущей папке.

По умолчанию используется [Ordered Mesh](docs/ORDERED_MESH.md); при разделении сети исключительность записи не гарантирована. [Raft-кворум](docs/QUORUM_FAILOVER.md) — отдельная опция. Подробнее: [клиенты](docs/ru/ADAPTERS.md) · [безопасность](docs/ru/SECURITY_DOCS.md).
