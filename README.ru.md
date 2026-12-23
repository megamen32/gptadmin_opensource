# BezHands

**macOS (Intel и Apple Silicon):** [скачать DMG](https://became.bezrabotnyi.com/download/macos/bezhands-macos.dmg) · [SHA-256](https://became.bezrabotnyi.com/download/macos/bezhands-macos.dmg.sha256). Сборка без Developer ID и нотариального заверения Apple. Сверьте контрольную сумму. Если macOS не узнаёт разработчика, после попытки запуска выберите «Системные настройки → Конфиденциальность и безопасность → Всё равно открыть».

[English](README.md) · [简体中文](README.zh.md) · [Документация](docs/ru/GETTING_STARTED.md) · [Компоненты](docs/ECOSYSTEM.md)

![ИИ-клиент подключается через BezHands Server к Client на разрешённой машине](docs/assets/client-hub-machine.svg)

BezHands Server проверяет доступ и направляет запросы к BezHands Client на разрешённой машине. Full объединяет Server и Client. Здесь Client — исполнитель, а не MCP-клиент ИИ.

- Подключайте Claude и другие MCP-клиенты; для Custom GPT доступно отдельное Action.
- Запускайте команды на одобренных устройствах и получайте результат.
- Управляйте доступом и подключайте другие MCP-сервисы.

## Самостоятельное размещение и доверие

BezHands изначально проектировался для самостоятельного размещения. Server находится под управлением владельца установки. Предоставляемый проектом FRP-туннель является необязательным сервисом для тех, у кого нет готового сетевого решения. Собственный домен предусмотрен как альтернатива. Предоставление транспорта само по себе не должно давать административных полномочий или прав на выполнение команд.

[Релизные артефакты](https://github.com/megamen32/gptadmin_opensource/releases) и [модель безопасности](docs/ru/SECURITY_DOCS.md) можно изучать независимо. Самостоятельное размещение ядра не означает, что все дополнительные интеграции и каналы загрузки независимы от внешних сервисов. Полная независимость и границы доверия требуют проверки конкретного релиза.

## Установка

Linux или macOS: при первой установке откроется настройка полного узла. Повторный запуск обновит установленную версию.

```bash
curl -s https://became.bezrabotnyi.com/install.sh | bash
```

Windows PowerShell:

```powershell
iwr -UseBasicParsing https://became.bezrabotnyi.com/install_win.ps1 | iex
```

[Установщик Windows](https://became.bezrabotnyi.com/download/windows/bezhands-setup.exe) ([SHA-256](https://became.bezrabotnyi.com/download/windows/bezhands-setup.exe.sha256)) · [Установка отдельного Client](docs/ru/SHELLMCP.md)

Если сайт недоступен, скачайте скрипт с GitHub для [Linux/macOS](https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/deploy/install.sh) или [Windows](https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/deploy/install_win.ps1). Оба выбирают последний полный стабильный выпуск и проверяют SHA-256 пакета перед установкой.

## Начало работы

1. Завершите настройку и сохраните публичный HTTPS-адрес Server.
2. Подключите MCP-клиент к адресу с `/mcp`, войдите и проверьте доступные инструменты. Custom GPT Action импортирует `/actions/openapi.yaml`.
3. Подтвердите устройство по отпечатку и запросите безопасную команду, например `pwd` на Unix. В ответе должен быть путь к текущей папке.

По умолчанию используется [Ordered Mesh](docs/ORDERED_MESH.md); при разделении сети исключительность записи не гарантирована. [Raft-кворум](docs/QUORUM_FAILOVER.md) — отдельная опция. Подробнее: [клиенты](docs/ru/ADAPTERS.md) · [безопасность](docs/ru/SECURITY_DOCS.md).
