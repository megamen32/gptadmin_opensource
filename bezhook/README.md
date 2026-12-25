# BezHook

Опубликуйте локальное HTTP-приложение по HTTPS. Для первой ссылки не нужны
аккаунт, токен или настройки шлюзов. В версии 1.2.4.9 можно выбрать свободное имя:

```
bezhook 3000 --sub myapp
  URL:      https://myapp.t.became.bezrabotnyi.com
```

Ту же публикацию может попросить агент: `bezhook mcp` это MCP-сервер с
инструментом `expose_service`, см. [ниже](#mcp-сервер).

Ссылка CLI публичная. Если посетители должны входить в систему, используйте
[инструмент `expose_service`](../docs/EXPOSE_SERVICE.md) в Bez Hands.
Он встроен в Server и Full (Server + Client) и по умолчанию требует входа.

## Установка одной командой

Linux / macOS:

```sh
curl -fsSL https://dl.t.became.bezrabotnyi.com/bezhook/install.sh | sh
```

Windows (PowerShell):

```powershell
iwr -useb https://dl.t.became.bezrabotnyi.com/bezhook/install.ps1 | iex
```

Один статический бинарник, никаких зависимостей (npx/pipx/npm не нужны).
Ставится в `~/.local/bin` (Linux/macOS) или `%USERPROFILE%\.local\bin` (Windows).

## Использование

```
bezhook <порт>                     имя от ключа этой установки, срок 72 часа
bezhook 3000 --sub myapp           запросить свободное имя myapp
bezhook 3000 --sub myapp --ttl 2h  освободить имя через два часа
bezhook --port 3000                флаг вместо позиционного аргумента
bezhook list                       открытые ссылки этого компьютера
bezhook stop <id>                  закрыть одну из них
bezhook mcp                        MCP-сервер для агентов
```

Без настроек флота доступен только локальный адрес loopback. `--sub` не меняет
ключ читателя и не снимает ограничений. Регистр не различается. Занятое,
служебное или выделенное по ключу имя вызовет ошибку, а не замену адреса.
Имя действует до подтверждённой остановки или истечения срока (до 72 часов).
Затем его может получить другой читатель. Не используйте такую ссылку как
постоянное подтверждение личности.

### MCP-сервер

Добавьте в настройки MCP-клиента (Claude, Codex, Cursor и другие):

```json
{"mcpServers": {"bezhook": {"command": "bezhook", "args": ["mcp"]}}}
```

Инструмент один, `expose_service`, с теми же действиями, что в Bez Hands:

```
expose_service({action:"create", port:3000, private:false})
expose_service({action:"list"})
expose_service({action:"revoke", id:"…"})
```

- Публикуется только этот компьютер и только адрес loopback. Аккаунт и хаб не нужны.
- Входа для посетителей здесь нет, поэтому без явного `private:false` ссылка не
  создаётся. Ссылки со входом делает `expose_service` в Bez Hands.
- `name` просит имя, как `--sub`. Срок по умолчанию час, не больше суток.
- Адрес возвращается, когда ссылка уже подключена. Она закрывается по сроку, по
  `revoke` и вместе с MCP-сервером, то есть обычно вместе с агентом.
- Команда и MCP-сервер видят ссылки друг друга: `bezhook list` покажет открытое
  агентом, `bezhook stop <id>` закроет.

### Другие провайдеры под капотом: cloudflared и ngrok

`--backend` выбирает основной провайдер (по умолчанию `frp` — наш флот). Чтобы
выбрать его и для команды, и для MCP-сервера, запишите `backend = "cloudflared"`
в `~/.bezhook.toml` или задайте `BEZHOOK_BACKEND`. Инструмент при этом не меняется.
Флаг `--also` запускает дополнительные одновременно:

```
bezhook 3000 --also cloudflared          # frp-флот + quick tunnel Cloudflare
bezhook 3000 --backend cloudflared       # только Cloudflare (без нашего флота)
bezhook 3000 --backend ngrok             # только ngrok (нужен NGROK_AUTHTOKEN)
```

- **cloudflared** (бесплатные quick tunnels): бинарник ищется в PATH,
  `~/.bezhook/bin`, `~/.local/bin`; URL вида `https://x-y-z.trycloudflare.com`
  печатается по мере получения. ПЕРЕД ЗАПУСКОМ quick-туннеля в этой сети
  (домашний провайдер) он у нас стабильно отдаёт 530/1033 — известная беда
  CF free tier; именованные туннели Cloudflare (как у хаба) работают. На
  «здоровых» к CF сетях провайдер работает как есть. Адрес выдаётся, когда имя
  уже видно в публичном DNS: BezHook спрашивает `1.1.1.1` напрямую. Другой
  сервер задаёт `BEZHOOK_DNS=host:port`, `BEZHOOK_DNS=off` убирает ожидание.
- **ngrok** (free for personal use): нужен установленный `ngrok` и
  `NGROK_AUTHTOKEN` в окружении (бесплатный аккаунт). URL берётся из журнала
  самого ngrok. У free-тарифа браузерам показывается
  warning-страница — для API-запросов добавляй заголовок
  `ngrok-skip-browser-warning`.
- Случайные URL: `--sub` работает только на `frp`; cloudflared/ngrok выдают
  свой случайный адрес, который печатается строкой `[ok] <provider> <URL>`.
- TTL и Ctrl-C действуют на все провайдеры сразу.

Флаги: `--sub`, `--port`, `--host`, `--ttl` (напр. `30m`, `72h`, `0`), `--endpoints host:port,...`,
`--token`, `--domain`, `--config`, `--quiet` (печатает только URL).

Переменные окружения: `BEZHOOK_BACKEND`, `BEZHOOK_DNS`, `BEZHOOK_TOKEN`, `BEZHOOK_ENDPOINTS`, `BEZHOOK_DOMAIN`,
`BEZHOOK_TLS_SERVER_NAME`. Конфиг-файл `~/.bezhook.toml` (все поля опциональны):

```toml
token = "..."
domain = "t.became.bezrabotnyi.com"
endpoints = ["became.bezrabotnyi.com:7000", "relay02.bezrabotnyi.com:27000", "relay01.bezrabotnyi.com:27001"]
default_ttl = "72h"
backend = "frp"
```

Приоритет: флаги > переменные окружения > `~/.bezhook.toml` > встроенные дефолты.

## Как это работает

- Клиент frp встроен в BezHook. Отдельный `frpc` не нужен.
- Без настроек флота клиент подключается к `became.bezrabotnyi.com:443`.
  Адрес появляется после регистрации. Остановить публикацию можно по Ctrl-C.
- Если настроены шлюзы и токен флота, сохраняется прежний режим: один адрес
  на нескольких шлюзах, например `https://myapp.t.became.bezrabotnyi.com`.
  Для него `--ttl 0` отключает таймер. Не используйте настройки флота для
  обычной публикации без аккаунта.

## Ограничения (честно)

- **HTTP/HTTPS vhost** (включая websockets) — как у frp `type=http`. TCP-порты
  вне HTTP не пробрасывает (можно добавить `--tcp` поверх frp `type=tcp`).
- Проверяйте доступность по содержимому приложения через выданную HTTPS-ссылку,
  а не по сообщению о подключении шлюза.
- Windows-бинарник собирается и подписывается checksum-ами, но
  runtime-тестов на Windows из этой среды не было — только Linux-прогон.

## Разработка

```
cd bezhook
make test      # go test ./...
make dist      # кросс-компиляция в dist/dl + SHA256SUMS
make deploy    # rsync на relay02:/var/www/bezhook (nginx отдаёт /bezhook/)
```

Исходники: `publisher/` (правила ссылок, общие с Bez Hands), `internal/standalone`
(те же правила на одном компьютере), `internal/links` (общий список открытых
ссылок в `~/.bezhook/links`), `internal/mcpstdio` (протокол MCP),
`internal/bezhook/plan.go` (слои настроек), `internal/bezhook/run.go` и
`fanout.go` (транспорты), `edge/` (cloudflared и ngrok для Bez Hands).
