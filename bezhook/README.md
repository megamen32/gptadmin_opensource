# BezHook

Опубликуйте локальное HTTP-приложение по HTTPS. Для первой ссылки не нужны
аккаунт, токен или настройки шлюзов. В версии 1.2.4.9 можно выбрать свободное имя:

```
bezhook 3000 --sub myapp
  URL:      https://myapp.t.became.bezrabotnyi.com
```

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
```

Без настроек флота доступен только локальный адрес loopback. `--sub` не меняет
ключ читателя и не снимает ограничений. Регистр не различается. Занятое,
служебное или выделенное по ключу имя вызовет ошибку, а не замену адреса.
Имя действует до подтверждённой остановки или истечения срока (до 72 часов).
Затем его может получить другой читатель. Не используйте такую ссылку как
постоянное подтверждение личности.

### Другие провайдеры под капотом: cloudflared и ngrok

`--backend` выбирает основной провайдер (по умолчанию `frp` — наш флот),
`--also` запускает дополнительные одновременно:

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
  «здоровых» к CF сетях провайдер работает как есть.
- **ngrok** (free for personal use): нужен установленный `ngrok` и
  `NGROK_AUTHTOKEN` в окружении (бесплатный аккаунт). URL берётся из
  локального agent API (:4040). У free-тарифа браузерам показывается
  warning-страница — для API-запросов добавляй заголовок
  `ngrok-skip-browser-warning`.
- Случайные URL: `--sub` работает только на `frp`; cloudflared/ngrok выдают
  свой случайный адрес, который печатается строкой `[ok] <provider> <URL>`.
- TTL и Ctrl-C действуют на все провайдеры сразу.

Флаги: `--sub`, `--port`, `--host`, `--ttl` (напр. `30m`, `72h`, `0`), `--endpoints host:port,...`,
`--token`, `--domain`, `--config`, `--quiet` (печатает только URL).

Переменные окружения: `BEZHOOK_TOKEN`, `BEZHOOK_ENDPOINTS`, `BEZHOOK_DOMAIN`,
`BEZHOOK_TLS_SERVER_NAME`. Конфиг-файл `~/.bezhook.toml` (все поля опциональны):

```toml
token = "..."
domain = "t.became.bezrabotnyi.com"
endpoints = ["became.bezrabotnyi.com:7000", "relay02.bezrabotnyi.com:27000", "relay01.bezrabotnyi.com:27001"]
default_ttl = "72h"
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

Исходники: `cmd/bezhook/main.go` (CLI, TTL, сигналы), `internal/bezhook/config.go`
(дефолты/слои конфига), `internal/bezhook/fanout.go` (frp-сервис на каждый шлюз,
мониторинг фаз прокси).
