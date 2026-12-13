# Обнаруженные дефекты

## Потеря ссылки на асинхронную задачу удалённого исполнителя

20 ноября 2026 года запрос через публичный MCP с действующей учётной записью выполнил команду на удалённом участнике, но `mcp.tasks.start` вернул `task_receipt_unavailable`. Все три проверяемые ноды в этот момент работали. В журнале физического владельца сохранились завершённая задача и ожидаемый stdout. Синхронный `mcp.call` на том же участнике вернул результат.

Для воспроизведения подключиться к писателю, вызвать `mcp.inspect` для `shell_exec` другого участника и создать через `mcp.tasks.start` задачу с уникальной строкой вывода. Сверить ошибку клиента с квитанцией у владельца по этой строке. Повторная отправка выполнит команду ещё раз. Место проверки квитанции — `go-hub/internal/hub/code_mode_tasks.go`, метод `createdTask`.

## Публикация пакета Node с ранее выпущенной версией

Публичная сборка от 16 ноября 2026 года прошла Product CI. Следующий workflow `Publish verified Node release` завершился на шаге `Check for an unpublished Node version`. Исходники пакета изменились после публикации версии 1139, а файл `VERSION` по-прежнему содержит 1139. Воспроизводится проверкой версии для той же ревизии публичного зеркала. [Журнал сборки](https://github.com/megamen32/gptadmin_opensource/actions/runs/43788689265)

## Штатный мониторинг на сотке и обновление пакета

20 ноября в 06:39 МСК `gptadmin-live-canary.service` на сотке завершился по таймауту чтения результата native MCP на обоих проверяемых адресах. Служба запускается на самой сотке, а `scripts/live_canary.sh` по умолчанию выбирает её же исполнителем. Такой таймаут сам по себе не устанавливает, доступен ли публичный MCP на 44. Для разбора посмотреть журнал службы и сравнить его с результатом команды на 44 через публичный `/mcp`. Состояние ранее отправленной задачи проверять чтением квитанции.

В 06:40 МСК служба `gptadmin-node-autoupdate.service` на сотке вернула `previous manager failure requires verified recovery before automatic retry`. Это защита после предыдущей попытки установки. Состояние воспроизводится чтением журнала службы и сохранённой квитанции установщика. До выяснения результата прежней попытки сохранять эту квитанцию.

## Прямые адреса Mac указывают на устаревшие маршруты

20 ноября клиент на 44 через общий адрес MCP получил контрольную метку и правильную аппаратную модель от Mini, Intel и M1. Все три исходящих WebSocket пережили две перезагрузки сотки. Для прямых HTTPS-адресов действует другая конфигурация. Прямой адрес Mini возвращает `502`, поскольку обратный SSH-туннель на 100 использует прежний адрес Mini. Прямой адрес Intel доступен через туннель на 100. По адресу M1 отвечает писатель. Проверить можно чтением `/version` через соответствующий SNI и сверкой ответа с локальным `/version` того же физического Mac. Затронуты запасные HTTP-маршруты в HAOS и nginx.

## Маршрут к сотке сразу после её возврата

20 ноября 2026 года в первые пять секунд после регистрации восстановленной сотки писатель уже показывал `ready`. Исходящее WebSocket-соединение сотки ещё устанавливалось. Запрос к её запасному HTTPS-адресу вернул ответ, который писатель не смог прочитать как квитанцию. Клиент получил HTTP 502 с неизвестным исходом. Воспроизводится запросом к самой сотке в промежутке между новой регистрацией lease и появлением хоста в `live_connections`. Ответы 44, 88 и Android в это время приходили. При проверке восстановления следует дождаться подключения и получить результат новой команды. Затронуты `go-hub/internal/hub/node_conn.go` и `node_peers.go`.

## Нестабильная проверка отмены stdio на macOS

При повторном запуске тестов пакета `go-shellmcp/internal/mcpclient` на Darwin ARM64 с Go 1.27.2 зафиксированы таймауты ожидания старта дочернего процесса и ошибки проверки отмены. Для воспроизведения выполнить `go test -count=20 ./internal/mcpclient` из `go-shellmcp`. В публичном запуске 44671869192 этот пакет прошёл. Тогда упала отдельная проверка уведомления в пакете `bridge`.

## Нативная память Node при параллельном Code Mode и отвергнутое лечение

15 ноября 2026 года на node-100 нода держала 19.3 ГиБ приватной анонимной памяти при стабильной Go-куче: 15.13 ГиБ приходились на 69269 анонимных исполняемых отображений, которые нода непрерывно накапливала, и хост достиг подтверждённого ядром истощения памяти. Первой версией причины названо то, что пакет `third_party/qjs` держит compilation cache wazero на весь процесс, поэтому движок с его нативным кодом никогда не освобождается.

Проверка 20 ноября эту версию не подтвердила. Цикл создания и закрытия QJS-рантайма в изоляции не течёт ни в одном варианте: на коде main 200 раундов дают +26 исполняемых отображений, вариант с отдельным кэшем на рантайм — +68. Реальный прирост на production-ноде 15 ноября был 12–48 отображений в минуту, то есть требовал параллельной компиляции одного и того же модуля в общий движок, а не последовательного цикла create/close. Поставленное лечение — отдельный compilation cache на каждый рантайм — добавляет около 250 мс к каждому вызову Code Mode (измерено: 11 мс против 260 мс на раунд) и ломает чувствительный к дедлайну путь: тест `TestCodeModeBlocksWASIHostTimers` в main с этим изменением падает с «module closed with context deadline exceeded». Поэтому изменение в корабельную линию не доставлено, а версия причины в навыке и в карточке инвентаря исправлена.

Для воспроизведения: в `go-hub/third_party/qjs` создать рантайм с функцией-листенером охраны WASI-опроса и лимитом памяти 32 МиБ, как в Code Mode, и закрыть его; затем сверить число анонимных `rwxp` отображений процесса через `/proc/<pid>/smaps`. Место проверки: `go-hub/third_party/qjs/runtime.go`, `go-hub/internal/hub/code_mode_runtime.go`, функция `codeModeDenyHostPolling`.

Дальнейшее измерение 20 ноября уточнило картину. На коде `origin/main` прирост на один запуск Code Mode составляет 0,220 отображения при последовательных запусках (200 прогонов) и 0,138 при параллельных (8 рабочих по 30 прогонов), то есть параллельность взрыва не даёт, и добавление сериализации инстанцирования хост-модулей результата не меняет (+53 против +47 отображений). Профиль кучи после параллельного прогона указывает на компиляцию хост-модулей движком wazevo и её трамплины. Прирост 15 ноября (12–48 отображений в минуту) в 10–40 раз выше измеренного на корабельном коде и не воспроизводится на нём: с тех пор менялся code-mode путь хаба. Наблюдение за возвратом дефекта остаётся за веткой RAM в `fleet-health` с подтверждением ядром.

Состояние на 20 ноября: корабельная линия `origin/main` не показывает накопления — у ноды на ревизии `40d08f76` за 16 минут работы ноль исполняемых отображений при 83 МиБ RSS, а producer не зафиксировал ни одного нарушения RAM за пять дней. Наблюдатель, который ловит возврат дефекта, уже существует: ветка RAM в `fleet-health` с подтверждением ядром.

## Полный прогон node не проходит из-за отсутствующего target_title

25 ноября 2026 года полный `go test ./...` дошёл до `go-hub/internal/node` и завершился на `TestSearchRowsCarryTargetTitle`. Тест получил строку результата поиска для `target: "hub"` без поля `target_title` и завершился сообщением `target "hub" has no target_title`. Изменение bounded-чтения истории операций этот путь не затрагивает.

Для воспроизведения выполнить `go test ./internal/node -run TestSearchRowsCarryTargetTitle -count=1 -v`. Отдельный запуск также падает, поэтому это самостоятельный дефект каталога search.
### 2026-11-20 — пароль HAOS в локальной инструкции GPTAdmin

При обычном чтении установленного gptadmin-dev-workflow в журнал инструментов попадает пароль из примера доступа к HAOS. Место — раздел Identity of this environment в локальном SKILL.md. Проверка без вывода значения — поиск наличия аргумента пароля в примере SSH с выводом только результата да/нет. Обнаружено при проверке зарегистрированного Agent Herder на сервере 100. Актуальность учётных данных неизвестна.

## Устаревший пин писателя у ридеров после смены авторитетного узла

20 ноября 2026 года публичная нода `node-intel.t.became.bezrabotnyi.com` отдавала 503 на всех маршрутах внешнего монитора. Тело ответа — `{"detail":"auth source differs from enrolled writer"}`, то есть отказ приложения, а не туннеля. У ридера явный `GPTADMIN_AUTH_SOURCE_ID` в `node.env.json` остался на прежнем писателе после переноса авторитета 17 ноября, тогда как применённый auth-снимок пришёл уже от текущего писателя. Гейт читателя сравнивает эти два значения и закрывает все защищённые пути.

Воспроизведение: на ридере сравнить `config/auth-continuity/state.json` (`writer_id`), `config/node-identity.json` (`writer_id`) и `node.env.json` (`GPTADMIN_AUTH_SOURCE_ID`). Расхождение первых двух с третьим означает 503. Актуальный писатель проверяется живым `/healthz` публичного Hub (`role`, `leader_id`).

Место проверки: `go-hub/internal/hub/auth_snapshot.go`, функция `authSnapshotGate` (сравнение `state.WriterID` и `s.cfg.AuthSourceID`), и `initializeAuthContinuityLocked`, где явный источник авторитетнее идентификатора ноды.

Наблюдение вне зоны ремонта: такой же устаревший явный пин найден в `gptadmin.env` ноды `admin-node-88` на node-88. Её публичный адрес сейчас не отвечает, поэтому подтверждённого пользовательского отказа по этому адресу нет. Автообновление пакета ноды на Intel Mac отдельно падает с `public release is older than installed Node` — проверять после любой публикации новой версии.

## Молчаливый откат реестра дочерних MCP при старте хаба

24 ноября 2026 года при восстановлении дочернего MCP `OmniRoute` на node-100 обнаружилось, что правка от 10 ноября была сделана не в том слое. `/etc/gptadmin/mcp-supervisor.json` — производный файл: он пересобирается из `/etc/gptadmin/mcp.json` функцией `_mcp_sync_go_supervisor_config()` (`cli.py:2884`, источник `MCP_CONFIG_FILE`, `cli.py:124`) при каждом старте хаба, а также командами `gptadmin mcp render|add|remove|install`. Правка только производного файла не переживает перезапуск: 24 ноября в 09:35:54 МСК перезапустился `gptadmin-hub` (`NRestarts=0`, PID 3370833), и через 54 с реестр снова содержал внешний адрес OmniRoute с секретом прямо в аргументах командной строки, а дочерний процесс упал — `health.process.state=stopped`, `protocol.state=unknown`, `tools_count=null`.

Симптом у пользователя: `mcp_tools` по ссылке `OmniRoute` возвращает `{"error":"EOF"}`, публичный адрес дочернего MCP не отвечает. Воспроизведение: изменить `/etc/gptadmin/mcp-supervisor.json` вручную, выполнить `gptadmin mcp render` и сверить — файл перезаписывается исходным значением из `mcp.json`. Место проверки: `cli.py:2884`, `cli.py:2929`, а также `/etc/gptadmin/mcp-agents.d/*.json` — это выведенные из обращения дескрипторы релеев, нативный ShellMCP их больше не читает, но секреты в них оставались.

Устойчивая правка от 24 ноября: запись `mcpServers.omniroute` в `/etc/gptadmin/mcp.json` переведена на локальный адрес `http://127.0.0.1:20128/api/mcp/stream` с `--header-file /etc/gptadmin/omniroute.headers` (режим `0640 root:admin`), секрет из аргументов командной строки убран. Проверено: `mcp_tools` — 110 инструментов, `schema_complete=true`; живой вызов `omniroute_get_health` отвечает; таргетированный поиск по каталогу отдаёт только этот дочерний MCP.

## Ключ OmniRoute в резервных копиях конфигурации

24 ноября 2026 года найдено одиннадцать файлов под `/etc/gptadmin`, содержащих открытый ключ OmniRoute: резервные копии реестра (`mcp-supervisor.json.bak.notify-allowlist.20261026T041148/041226/041440/041458/041531/041705`, `mcp-supervisor.json.bak.atv-singleton-20261025`, `mcp-supervisor.json.pre-s21-network-mcp`) и устаревший дескриптор `mcp-agents.d.bak.localhub.20260705_063757/omniroute.json`. Последний имел режим `0664` и был доступен на чтение любому пользователю хоста — режим ужесточен до `0600`. Остальные копии закрыты правами владельца (`0600` и `0640 root:admin`), их содержимое сохранено как есть: это исторические снимки, а сам ключ берётся из `OMNIROUTE_API_KEY` в `/home/admin/.omniroute/.env` и может быть восстановлен оттуда.

Проверка без вывода значения: сравнить хеш содержимого `/etc/gptadmin/omniroute.headers` с хешем найденного значения в каждом файле и проверить биты чтения для группы и остальных. Отдельно к записи: `/etc/gptadmin/outbox.quarantine/1781835074409-result-ta<OPENAI_KEY>.json.quarantine.20260619_145514` (режим `0644`, 144 МБ) содержит открытый ключ другого сервиса, не OmniRoute; файл не менялся, так как к этому ремонту не относится.

## Расхождение режимов при записи реестра дочерних MCP

24 ноября 2026 года замечено, что запись реестра через `mcp_manage upsert` в хабе создаёт `/etc/gptadmin/mcp-supervisor.json` с режимом `0600`, тогда как `gptadmin mcp render` из CLI пишет тот же файл с режимом `0640`. После upsert режим возвращался к `0640` вручную, чтобы не отличаться от остальных файлов `/etc/gptadmin`. Само расхождение безвредно, но приводит к тому, что сравнение режимов двух путей записи даёт ложный вывод о ручной правке. Место проверки: запись реестра в нативном ShellMCP и `_json_write` в `cli.py`.

## Память Hindsight: запись принимается, чтение не возвращается

24 ноября 2026 года инструменты памяти Hindsight на этом репозитории принимают запись (`retain` — «Memory storage initiated»), но чтение (`recall`, поиск по страницам) падает с `Failed to generate batch embeddings` и ответом nginx `502 Bad Gateway` в теле ошибки. Сервис при этом жив: `GET https://hindsight.bezrabotnyi.com/health` — `200`, `status: healthy`, `database: connected`. Значит, отказ находится на стороне поставщика эмбеддингов за сервисом, а не в базе памяти, и чтение записанного невозможно до восстановления этого поставщика. Проверка без вывода значения: вызвать `recall` по любому запросу и сверить тело ошибки; отдельно сравнить `GET /health` и `GET /v1/default/banks` (401 — требуется токен из `/home/admin/.hindsight/coding-agent.json`).

## Повторное закрытие 503 у ридеров при рестарте ноды во время смены лидера

24 ноября 2026 года внешний монитор снова зафиксировал недоступность `node-intel.t.became.bezrabotnyi.com`: `http=503`, `curl_exit=0` в прогонах 06:42:42, 06:53:02 и 07:03:43 UTC (последний здоровый прогон — 06:32:23 UTC, 307). Тело ответа — `{"detail":"auth source differs from enrolled writer"}` (54 байта с переводом строки), то есть это снова гейт ридера, а не туннель или nginx.

Отличие от случая 20 ноября: явный пин не устарел. Все три версии `node.env.json` за 24 ноября (до обновления 09:12, перед обновлением 09:43 и текущая) содержат один и тот же `GPTADMIN_AUTH_SOURCE_ID=bd0bf8c4-…`, равный `writer_id` применённого снимка и `leader_id` живого Hub. Совпадение восстановилось само после того, как нода пересоединилась и переписала `config/auth-continuity/state.json` (10:12, `generation=2288`).

Проверенная последовательность: 09:35:08–09:36:26 mesh теряет лидерство («no quorum-confirmed Hub leadership», писатели отвечают 502/503), 09:43:23 нода перезапускается автообновлением (`autoupdate.log`: `{"ok": true, "build_version": 1151, "git_commit": "21900875…"}`), в окне 09:43–10:09 гейт закрыт, 10:09:26 нода перезапускается ещё раз, 10:09:31 в `node.log` — `node connection established writer=https://mcp.bezrabotnyi.com`, 10:12 снимок перезаписан и гейт открыт. Одновременно в том же прогоне монитора `node-mini.t.became.bezrabotnyi.com` тоже отдавал 503 и восстановился вместе с node-intel, то есть закрывались несколько ридеров сразу.

Место проверки: `go-hub/internal/hub/auth_snapshot.go`, функция `authSnapshotGate` (сравнение `state.WriterID` и `s.cfg.AuthSourceID`), и `initializeAuthContinuityLocked`.

Наблюдение, не устранённое здесь: гейт отвечает до ingress-логгера, поэтому в `node.log` ноды в окне отказа нет ни одной записи `ingress … status=503` для `path=/`, хотя внешний клиент получал 503. Пустой нода-лог не доказывает отсутствия отказа.

Рекомендация к продукту (вне зоны ремонта этого инцидента): рестарт ридера не должен оставлять гейт закрытым до получения снимка от текущего лидера, а обновление пакета ноды — переживать потерю лидерства mesh без выставления пользователю 503.

## Несовпадение имени в сертификате для www.became.bezrabotnyi.com

24 ноября 2026 года внешний монитор отмечает `www.became.bezrabotnyi.com` как недоступный: `curl_exit=60`, `SSL: no alternative certificate subject name matches target host name 'www.became.bezrabotnyi.com'`. Сервер отдаёт сертификат `CN=44.bezrabotnyi.com` (SAN-лист на 21.10.2026 содержит `became.bezrabotnyi.com` и `became.bezrabotnyi.com`, но не `www.became.bezrabotnyi.com`), хотя vhost `www.became.bezrabotnyi.com` в nginx node-100 объявлен и использует отдельный `listen 127.0.0.1:8444 ssl` с сертификатом Let's Encrypt для `became.bezrabotnyi.com`.

Воспроизведение: `openssl s_client -connect www.became.bezrabotnyi.com:443 -servername www.became.bezrabotnyi.com` показывает `subject=CN = 44.bezrabotnyi.com` и отсутствие `www.became.bezrabotnyi.com` в SAN; `curl -sS https://www.became.bezrabotnyi.com/` падает с кодом 60.

Место проверки: сертификат `/etc/letsencrypt/live/t.became.bezrabotnyi.com/fullchain.pem` и его SAN-набор на ingress, выдающий сертификат для `44.bezrabotnyi.com`. Не устранено в этом инциденте: правка сертификатов вне зоны отказа node-intel.

Уточнение к правилу проверки ридеров (24 ноября 2026): ридер, у которого в `node.env.json` нет явного `GPTADMIN_AUTH_SOURCE_ID`, не остаётся без источника — `initializeAuthContinuityLocked` (`go-hub/internal/hub/auth_snapshot.go`) подставляет писателя из `config/node-identity.json` (`writer_id`). Такой ридер следует за писателем сам, но всё равно попадает в отказ, если идентичность и применённый снимок обновляются в разное время: в окне аварии 24 ноября `node-mini.t.became.bezrabotnyi.com` отдавал внешним клиентам то же тело `auth source differs from enrolled writer` (54 байта), что и `node-intel`, и восстановился одновременно с ним. Поэтому проверять надо все три идентификатора у каждого ридера, а не только явный пин.

### 2026-11-24 — повторный 503 у ридеров из-за снимка от фолловера (мигание, а не поломка)

24 ноября 2026 года `node-intel.t.became.bezrabotnyi.com` снова уходил во внешний 503, но уже мигающими окнами: продюсер показал 307 в 08:11 UTC, затем 503 в пяти прогонах подряд (08:21, 08:31, 08:42, 08:52, 09:03) и снова 307 в 09:15 и 09:26. Ключ к картине — в журнале ноды в 11:19:30 локального: `node connection established writer=https://s88-node.t.became.bezrabotnyi.com`, а через две минуты пошли 503. `s88-node` при этом фолловер: `/healthz` отдаёт `node_id=250208ba8276dcc81fecad94e4839653`, `role=follower`, `hub_ready=false`, `ok=false`, при `leader_id=bd0bf8c4-…` у лидера на node-100.

Механизм: ридер принимает `writer_id` и `writer_url` из ответа heartbeat того, к кому обратился (`go-hub/internal/hub/node_membership.go`, блок `heartbeatResponse.WriterURL`), и его список маршрутов `quorum_hubs` содержит всех членов кластера вместе с фолловерами. Ответ фолловера приводит к тому, что применённый auth-снимок несёт writer id не того писателя, что закреплён в `GPTADMIN_AUTH_SOURCE_ID`, и гейт читателя закрывается на все защищённые пути (`{"detail":"auth source differs from enrolled writer"}`, 54 байта). Перезапуск ноды лишь кратко поднимает площадку: на диске остаётся последний валидный снимок, а следующая синхронизация снова закрывает гейт.

Место проверки: `go-hub/internal/hub/node_membership.go` (приём writer identity и ротация `quorum_hubs`), `go-hub/internal/hub/auth_snapshot.go` (гейт `authSnapshotGate`), `go-hub/internal/hub/member_executor_queue.go` (`memberWriterRoute`).

Исправление пришло с релизом: в сборке 1152 (commit `17a114b8`) `membershipApplyControlSnapshot` отвергает снимок, чей writer id не совпадает с известным писателем ридера («A snapshot is authoritative only from the pinned writer identity»), и ридер сохраняет последний валидный снимок вместо ухода в 503. Нода на Intel обновилась автопоиском; после обновления в её журнале нет ни одного 503, а источник даёт два подряд здоровых прогона. Отдельного изменения кода в этом инциденте не потребовалось.

Наблюдение для владельца релиза: ридер с явным пином остаётся строгим — после каждой смены авторитетного узла его нужно перепривязывать вручную, а перенос авторитета на новый writer id (`a5a875dd-…` в идентичности hub на node-100 против `bd0bf8c4-…` в пине ридера) оставляет площадку закрытой до перепривязки или до отказа от явного пина.

Уточнение к релизной защите: проверка «снимок авторитетен только от закреплённого писателя» в сборке 1152 сравнивает writer id снимка с **идентичностью ридера** (`nodeIdentity.WriterID`, который сам обновляется из heartbeat-ответов), тогда как гейт читателя сравнивает применённый снимок с **явным пинoм** `GPTADMIN_AUTH_SOURCE_ID`. Поэтому релиз снимает вариант «снимок пришёл от фолловера» (ридер сохраняет последний валидный снимок и не уходит в 503), но не снимает вариант «авторитет переехал на новый writer id»: у ридера с явным пином гейт закроется до ручной перепривязки. В журнале ридера это видно прямо — строки `control snapshot writer mismatch got=<writer снимка> want=<известный писатель>` (24.11 06:07 локального: `got=bd0bf8c4…`, `want=a5a875dd…`; 22.11: `got=f300f838…`, `want=250208ba…`); таких отказов в журнале 512. Их появление — признак рассинхронизации авторитета, а не новая поломка площадки.

### 2026-11-24 — нода на Intel Mac выгружена из launchd: публичная площадка отдаёт 502

24 ноября 2026 года около 15:32 UTC публичная нода `node-intel.t.became.bezrabotnyi.com` начала отдавать внешним клиентам 502 (HTML-страница nginx), тогда как предыдущие эпизоды этого дня давали 503 с JSON-телом гейта. Разные коды — разные классы отказа: 502 означает отсутствие upstream, то есть за туннелем нет процесса.

Картина: туннель и Mac были живы (на node-100 `127.0.0.1:19083` и `127.0.0.1:2223` слушал `sshd`, Mac отвечал по реверс-SSH, loopback-upstream сбрасывал соединение), но на Intel Mac процесс ноды не работал: `com.gptadmin.node` отсутствовал в `launchctl list`, `launchctl print gui/501/com.gptadmin.node` отвечал «service not found», порт 19001 не слушался. Последняя запись `node.log` — 18:34:48 локального (15:34:48 UTC), одновременно с правкой `com.gptadmin.node.plist` в 18:34 и падением одноразовой задачи `com.gptadmin.node.writer-route-reload-20251124` с exit status 5: задача выгрузила сервис и не смогла его поднять.

Место проверки: `gptadmin_node_macos_manage.py status` — `{"installed": true, "build_version": 1152, "launchd_loaded": false, "identity_present": true}`, то есть пакет и идентичность целы, не загружен только launchd. Исправление: `launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.gptadmin.node.plist` → `state = running`, порт 19001 слушается, статус менеджера `launchd_loaded: true`, генерация auth-снимка выросла (2292 → 2296), внешний монитор дал `http=307 healthy=true`.

Наблюдение для владельца lifecycle: `gptadmin_node_macos_manage.py install` перегенерирует plist из `node.env.json` и тем самым отменил бы намерение оператора (в этом эпизоде plist содержал очищенный `GPTADMIN_NODE_WRITER_CONNECT_TO`, а `node.env.json` — прежний адрес). Поднимать выгруженный сервис нужно существующим plist через `launchctl bootstrap`, не через `install`. Отдельно: одноразовая задача, которая выгружает LaunchAgent и затем падает, оставляет ноду выгруженной и площадку на 502 до ручного подъёма — у таких задач должен быть откат, поднимающий сервис.

Продуктовый разрыв, найденный при разборе этого эпизода: `gptadmin_node_macos_autoupdate.py` при совпадающей сборке завершает работу с `{"updated": false, "reason": "already_current"}` и не проверяет состояние launchd. Поэтому выгруженный LaunchAgent ноды автопоиском не восстанавливается: публичная площадка оставалась на 502 около 23 минут, пока сервис не подняли вручную через `launchctl bootstrap`. Место правки: `go-hub`-сборка `scripts/gptadmin_node_macos_autoupdate.py`, функция `update()` — до раннего выхода по `already_current` нужно проверять `launchd_loaded` (например, через `gptadmin_node_macos_manage.py status`) и поднимать сервис существующим plist. Отдельно: одноразовые задачи, выгружающие LaunchAgent, должны иметь откат, поднимающий сервис, иначе одна ошибка оставляет публичную ноду недоступной.

Исправление предложено в PR #125 (`codex/macos-autoupdate-heal-unloaded-service`): автопоиск проверяет состояние launchd до выбора релиза и поднимает выгруженный сервис существующим plist через `load_service()`, не трогая уже загруженный; в отчёт `already_current` добавлено поле `service_restored`. Релиз с этим изменением публикуется владельцем выпуска, до него ноды продолжают вести себя как раньше.
### 2026-11-29 — REST-сценарий peer_run упирается в контекст инструкций

Запуск `python3 tests/e2e/node/peer_run.py .tmp/e2e-bin/gptadmin-node --protocol rest` остановился на первом вызове `POST /mcp-relay/call` на узле A с HTTP 428. До проверки квитанции shell-задачи сценарий не дошёл. Ожидалось, что сценарий пройдёт допуск и проверит маршрутизацию к узлу B.

Место проверки — `call()` в `tests/e2e/node/peer_run.py`. Он не обрабатывает ответ `instructions_required` с контекстом для повторной отправки. В `origin/main` этот вызов и проверка в `requireInstructionContext()` устроены так же. Дефект обнаружен на локальном стенде потокового копирования. Базовый бинарник в этом отдельном сценарии не перепроверялся.

### 2026-12-01 — нода Intel объявляет 14 ключей executor_meta, пиры держат белый список из 13

На Intel Mac нода `/Users/nikitarozanov/Library/Application Support/GPTAdmin/Node` (сборка 1184, `f789bb509f496818c44b5f46c11079089c75d7ce`) в журнале `logs/node.log` периодически получает от пиров отказ на свой membership-heartbeat:

`2026/12/01 19:22:26 membership heartbeat failed writer=https://s88-node.t.became.bezrabotnyi.com err=status 400: {"detail":"executor meta key limit exceeded"}`

На 01.12 таких отказов 8, первый — 19:22:26; параллельно 5 неудачных `control snapshot pull failed writer=https://s88-node...` (context deadline exceeded). Итог — ридер не обновляет membership у этого писателя и не вытягивает у него control-snapshot; поколение снимка ридера стоит (`config/auth-continuity/state.json`: `generation=2567`), тогда как `auth_generation` хаба на `https://mcp.bezrabotnyi.com` уже 2569.

Место проверки — `go-hub/internal/hub/node_membership.go`, `validateNodeExecutorMeta()`. Объявление `executor_meta` в heartbeat сверяется с белым списком `nodeExecutorMetaKeys` (`nodeExecutorMetaIntKeys` + `nodeExecutorMetaStringKeys`) в два шага: сначала количество ключей (`executor meta key limit exceeded`), затем допустимость каждого ключа (`executor meta key not allowed: <key>`).

Проверено измерением на трёх пирах и на хабе node-100 (`/admin/api/nodes/heartbeat` от имени ридера): пир принимает ровно 13 ключей и отвергает 14-й (`executor meta key limit exceeded`), а ключ `file_stream_version` отвергает как неизвестный (`executor meta key not allowed: file_stream_version`) — то есть у пиров белый список из 13 ключей. У ридера список из 14: в `nodeExecutorMetaIntKeys` его добавил коммит `3ed4d6a5` («expose_service: HTTPS URL for a service on any fleet host (#136)», 30.11), и `file_stream_version` в объявление попадает из `server.go` (`meta["file_stream_version"] = 1`, когда у агента есть file-share executor).

Ключевое наблюдение: `/version` не доказывает одинаковое содержимое белого списка — проверять надо поведением. `s88-node` и `quorum44-node` заявляют `build_version=1184` и `git_commit=f789bb509f496818c44b5f46c11079089c75d7ce`, чей исходник содержит 14 ключей, но 14-й ключ эти пиры отвергают; `s100-node` и хаб `mcp.bezrabotnyi.com` заявляют `build_version=go-dev`, `git_commit=worktree` и ведут себя так же. У пиров бинарник помечен `mod github.com/megamen32/gptadmin/go-hub (devel)`, то есть собран из рабочей копии, а не из заявленного коммита.

Гипотеза (не доказана): разошлись не бинарники, а деревья сборки — пиры собраны до коммита `3ed4d6a5`, а ридер после. Проверить сравнением содержимого `node_membership.go` в деревьях, из которых собраны артефакты пиров (сборка с `(devel)` в build-info не оставляет метки ревизии).

Следствие для владельца протокола: список ключей — константа каждой сборки, и добавление ключа в одну ноду без синхронной пересборки остальных ломает heartbeat между ними. Пока гейт открыт (явный пин `GPTADMIN_AUTH_SOURCE_ID` = `state.writer_id` = `node-identity.writer_id` = живой `leader_id` = `bd0bf8c4-f7fe-4d1b-a82c-aa0862e11bd8`), публичная площадка отвечает 307/200/401 и внешний монитор здоров (129/129 прогонов за 01.12, неуспешных нет с 27.11), но ридер теряет связь с авторитетом — при следующей смене лидера это возвращает прежний 503.

Варианты исправления (выбор за владельцем GPTAdmin, молча не применялись): пересобрать и развернуть пиров из дерева с тем же списком ключей, что у ридера; не объявлять `file_stream_version`, пока пиры его не принимают; принимать на приёмной стороне неизвестные ключи вместо 400. Сопутствующее наблюдение: диагностический POST `/admin/api/nodes/heartbeat` пиру пишет в membership-состояние пира, поэтому после такой пробы запись о ридере нужно дождаться настоящего heartbeat-а ноды.

### 2026-12-01 — публичный CI красный после PR #144 (ordered mesh по умолчанию): три Go-теста и failover-джобы

После слияния PR #144 «T11b: default ordered mesh and seed legacy control state» (коммит `2d1cba44`, слит 01.12 20:51 UTC) публичный CI зеркала `megamen32/gptadmin_opensource` на `main` падает. Проверено локально на приватном дереве: `cd go-hub && go test ./internal/hub/ -run 'TestExposeReachesServiceOnRemoteNodeIncludingWebSocket|TestMCPToolsExposeCompactCanonicalNames|TestSecretDiscoveryContract'` даёт:

- `TestMCPToolsExposeCompactCanonicalNames` — описание инструмента `discover` стало 264 байта при лимите 180 (`server_test.go:423`); текст изменён в `server.go` в PR #144.
- `TestSecretDiscoveryContract` — `discover("password" | "secret" | "api key")` больше не содержит примера вызова `secret_request` (`secret_discovery_test.go:38`).
- `TestExposeReachesServiceOnRemoteNodeIncludingWebSocket` — `Get "http://127.0.0.1:30979/page": context deadline exceeded` (`expose_node_test.go:78`).

Точечный бисект по `origin/main`: на `cbf4b041` (PR #142) и `d425b462` (PR #143) эти тесты проходят, на `2d1cba44` (PR #144) — падают. На ветке-источнике `origin/gptadmin-ordered-t11b` (tip `d097cb54`) они тоже падают, то есть исправление в полёте не доведено. В CI дополнительно красные джобы `Real failover (quorum-fencing | quorum-outages | quorum-storage | quorum-dispatch-capacity | member-outage)`, `Public Python and CLI regressions (shard 1)`, `Exact Node package (linux/amd64)` и `Go source regressions` (шарды 0 и 3).

Отдельно о гейте публикации: джоб `Publish verified Node and full release` триггерится по `workflow_run` от `Public Product CI` с условием `requested` (первая попытка), то есть стартует одновременно с CI, а не после его зелёного результата. Но публикация всё равно требует успеха: `tools/wait_ci_release.py` вызывает `validate_run`, которая отклоняет CI-прогон, завершившийся с conclusion != success, и ждёт артефакты ровно этой попытки. Для двух моих коммитов публикации не было вовсе: они меняли только `bugs.md`, а scope релиза — `VERSION|cli.py|go-hub/*|go-shellmcp/*|scripts/gptadmin_node_*.py|...` (`source_changed=false`), поэтому джоб корректно ничего не выпустил; последний публичный Node-релиз остался `node-v1184-f789bb509f49` от 30.11. То есть красный CI не привёл к выпуску плохой версии, но и «успешный» workflow сам по себе не означает, что релиз опубликован, — сверять нужно состав опубликованных тегов и версий.

Место проверки — `go-hub/internal/hub/server.go` (описания инструментов и тексты `discover`), `go-hub/internal/hub/expose_node_test.go`, `go-hub/internal/hub/secret_discovery_test.go`, `go-hub/internal/hub/server_test.go`. Принадлежность владельцу PR #144; правка здесь не выполнялась.

### 2026-12-02 22:50 — WAN-шлюз на роутере закрыл `mcp.` после перехода узла в ordered-режим (1188)

- **Симптом:** снаружи (и с самого node-100 через публичный IP) TLS к `mcp.bezrabotnyi.com` обрывается сразу после ClientHello (`unexpected eof`, 0 байт прочитано). То же для `gptadminmcp.` и `your-subdomain.t.gptadmin.`. Изнутри LAN узел и nginx отвечают нормально. Последний публичный запрос дошёл 02.12 в 20:07; узел перезапущен на 1188 в 20:49 (autoupdate, drop-in `zzzzzz-node-autoupdate.conf` от 20:17).
- **Причина (проверено по коду и конфигу):** роутер (`/etc/haproxy-became.cfg`, frontend `public_https_sni`, 443 → 203.0.113.10:19443) пускает эти SNI только на цели с прошедшей проверкой: `/healthz` должен содержать `quorum_mode:"owner_local"` и `cluster_id:"control-20261120t124505z-d115dc"`; иначе — backend `gptadmin_wan_closed` без серверов. С commit `d097cb54` (01.12, «make mesh mode default») `GPTADMIN_MESH_MODE` по умолчанию `ordered`, а `New()` в ordered-режиме очищает `QuorumConfigFile` (`server.go`, `if cfg.MeshMode == "ordered"`): кворум не открывается, `/healthz` отдаёт `{"ok":true}` без полей кворума, `/version` — без `quorum_mode`. Обе цели (server100 и haos) не проходят проверку → шлюз закрыт. Тот же конфликт ломает `gptadmin-node-autoupdate` («quorum admission refused: 'cluster_id'»).
- **Воспроизведение:** `curl -sS -m 8 https://mcp.bezrabotnyi.com/healthz` снаружи; для сравнения `curl --connect-to mcp.bezrabotnyi.com:443:203.0.113.10:443 https://mcp.bezrabotnyi.com/healthz` → `{"ok":true}` 200.
- **Что сделано (временное, обратимое):** в `/etc/hosts` на node-100 `mcp.` и `gptadminmcp.` закреплены за `203.0.113.10` (как уже сделано для `your-subdomain…`), клиенты на этом хосте работают. Снаружи имена остаются закрыты. Режим узла и проверку на роутере не менял.
- **Нужно решение владельца:** (А) узел держит ordered → шлюз должен получать подтверждение для ordered-режима (сейчас его нет на проводе; правка `healthz`/`version` + `scripts/gptadmin_server01_ingress.py` + выкладка на роутер); (Б) узел возвращается на прежний режим (`GPTADMIN_MESH_MODE` ≠ ordered) → проверка снова проходит, но это откат активного перехода на ordered, со всеми записями, сделанными в ordered-хранилище с 20:49.

### 2026-12-03 — цикл перезапусков писателя на 100 и 6–21% 5xx на публичном входе

С 00:00 3 декабря доля ответов 5xx на публичном входе выросла с фоновых 0.2–0.6% (27.11–02.12, `/var/log/nginx/access.log.1`) до 7.8% (00:00), 7.6% (01:00), 6.3% (02:00), 14.9% (03:00) и 20.8% (04:00) — по `/var/log/nginx/access.log`. nginx записал за день 6279 сообщений `no live upstreams` для апстрима `gptadmin_hub_active`, в котором только `127.0.0.1:9001` и отключённый запасной `127.0.0.1:19001` (у standby и failover-контроллера гейт `ConditionPathExists=!/etc/gptadmin/nodes/primary.env`, поэтому резерв не поднимается).

В 03:50:43–04:06:30 `gptadmin-hub.service` ушёл в цикл: `Main process exited, code=exited, status=1/FAILURE` каждые 1–4 секунды, счётчик systemd дошёл до 40. Последняя запись лога node перед каждым выходом — `auth_audit ... path=/admin/api/node/drain` (ctl_token), следом `context deadline exceeded`, то есть выход следом за невыполненным drain. Позже выходы повторялись в 04:10:41 и 04:17:15; сейчас писатель жив (сборка 1193, коммит `d844ee8d`).

Пакетное обновление при этом отказывает штатно: `gptadmin-node-autoupdate.service` каждые ~10 минут завершается кодом 1 с `GPTAdmin quorum admission refused: voter readback unavailable: 100`, затем `ordered writer is not shared by all nodes` и `admission channel closed or invalid`. Гейт — `private/ops/native-quorum-update/gptadmin_node_quorum_admission.py`, он читает голосующих по SSH. Ростер ordered-mesh на сотке (`/etc/gptadmin/ordered-mesh/roster.json`) содержит только саму сотку, а в реестре членов (`/admin/api/nodes`) у всех, кроме `shell:haos` и `shell:admin-node-100`, `last_seen` нулевой.

Состояние нод: сотка — 1193 (`d844ee8d`), 88 — 1193 (`d844ee8d`), 44 — 1190. Установленная на сотке сборка 1193 не входит в `origin/main` (там 1191) и лежит на цепочке поверх head открытого PR #166 (`9e2b6f5`).

Отдельная расхождённость по 88: нода жива и публикуется на `203.0.113.10:9088`, а nginx в `svc_gptadmin_node_api` и `svc_gptadmin_quorum_88` (`/etc/nginx/conf.d/portable-ingress-upstreams.conf`) указывает на `203.0.113.10:9001`, где никто не слушает — `bezhook-s88-unified.service` на 9001 отключён. Поэтому 88 не виден как сосед.

`hindsight.bezrabotnyi.com` и `agentmemory.bezrabotnyi.com` — это vhost'ы на 88 (`38888` и `33113`), а не локальные службы сотки. `agentmemory` на 33113 отвечает 200; `hindsight` на 38888 не слушается и был отключён на 88 намеренно 02.12 20:11 (в `/home/admin/.hindsight/` лежит `disable-backup-20261202-201135`), то есть его 502 — следствие того решения, а не следствие цикла перезапусков.

Отдельно про диск: `/` был заполнен на 99% (20 GB свободно), а нода держала превышение бюджета ShellMCP на 1.65 GB (`protected_bytes=2173658571` при `limit_bytes=524288000`, см. `go-shellmcp/internal/storagebudget/budget.go`). Освобождено 9 GB: 104 осиротевших `.staging-*` в `/opt/gptadmin-node/versions` (3.6 GB), 165 старых версий ноды с сохранением `current` и 20 свежих (5.8 GB), 13 отключённых snap-ревизий. После уборки писатель и `/healthz` проверены.

Место проверки — `private/ops/native-quorum-update/gptadmin_node_quorum_admission.py` (отказ по quorum admission и SSH-читание голосующих), `go-hub/internal/hub/ordered_control.go` и `ordered_observer.go` (состав и роли ordered-mesh), `/etc/gptadmin/ordered-mesh/roster.json` (ростер состоит только из сотки), `/etc/nginx/conf.d/portable-ingress-upstreams.conf` (устаревший порт 9001 у 88), `go-shellmcp/internal/storagebudget/budget.go` (учёт бюджета хранилища). Воспроизведение: `journalctl -u gptadmin-hub.service --since '2026-12-03 03:50'`, `journalctl --namespace=application --since '2026-12-03 03:50'`, `journalctl -u gptadmin-node-autoupdate.service --since '-1h'` и сравнение доли 5xx по часам в `/var/log/nginx/access.log` с `access.log.1`. Правка не выполнялась: механика ordered mesh и сборка 1193 находятся в работе по PR #166 и её продолжению, а состав кластера и порт 88 — решение владельца.

### 2026-12-03 — читатели ordered mesh следуют за несуществующим writer'ом, гейт обновления отказывает

Гейт `private/ops/native-quorum-update/gptadmin_node_quorum_admission.py` требует, чтобы ровно одна нода имела `role=writer`, у неё `writer_id` совпадал с `node_id`, и **все** ноды называли одного и того же writer'а. Проба трёх голосующих (теми же SSH-маршрутами и тем же `PROBE`, что и у гейта) даёт расхождение:

| нода | сборка | mesh_mode | role | node_id | writer_id |
| --- | --- | --- | --- | --- | --- |
| 44 | 1190 (`53793c69`) | ordered | reader | `764231b2…` | `d5afca66b9…` |
| 88 | 1193 (`d844ee8d`) | ordered | reader | `250208ba…` | `d5afca66b9…` |
| 100 | 1193 (`d844ee8d`) | ordered | writer | `bd0bf8c4…` | `bd0bf8c4…` (себя) |

Идентификатор `d5afca66b9860781bf232f02be47de9cb073156523ba1d76463a0d8987dfd920` не найден ни в `/etc/gptadmin/`, ни в `/var/lib/gptadmin-node/`, ни в реестре членов `/admin/api/nodes` на сотке — оба читателя следуют за writer'ом, которого нет. HAOS (`203.0.113.10:9001`) на сборке 1184 вообще не сообщает ordered-полей. Из-за расхождения гейт отвечает `GPTAdmin quorum admission refused: ordered writer is not shared by all nodes` и `admission channel closed or invalid`, `gptadmin-node-autoupdate.service` остаётся в failed; drain на сотке не завершается (`context deadline exceeded`), писатель выходит с кодом 1, и публичный вход отдаёт 5xx. Подробная хронология и привязка к 5xx — в записи от 03.12 выше.

44 отстаёт на одну сборку: он на `53793c69` («Report local identity as ordered writer»), 88 и 100 — на `d844ee8d` (после «Keep ordered readers out of membership writer loop»), то есть читатели несут прежний writer id.

Место проверки — `go-hub/internal/hub/ordered_control.go`, `ordered_observer.go`, `auth_snapshot.go` (доставка writer id читателям) и `go-hub/internal/hub/node_membership.go` (приём writer identity). Воспроизведение: прогнать `PROBE` из `gptadmin_node_quorum_admission.py` на 44, 88 и 100 и сравнить поля `role`, `node_id`, `writer_id` в `/healthz`. Правка не выполнялась: распространение writer id в читателей — работа по PR #166 и его продолжению, а выбор между сменой writer'а и сменой идентичности читателей — решение владельца.

### 2026-12-03 13:15 — проверка стабильности: hub перезапущен без лидера, всё отдаёт 503 `quorum_leader_unavailable`

Только диагностика (чтение журналов, конфигов и HTTP-проб). Сервисы, конфигурацию и кворум не менял.

- **Симптом (главное):** с 13:00:13 MSK `/healthz` отдаёт 503 `{"ok":false,"quorum_mode":"owner_local","role":"follower","leader_id":"","hub_ready":false,"voter_count":3}`; все MCP- и admin-запросы — 503 `quorum_leader_unavailable` («this GPTAdmin node has no quorum-confirmed Hub leadership»). Проверено через штатное подключение ZCode (`discover` → ошибка) и напрямую на `127.0.0.1:9001` и на публичном имени. Собственный исполнитель узла пишет `queue poll failed … quorum_leader_unavailable` каждые 5 с.
- **Контекст:** тот же бинарник 1193 / `d844ee8d` с 10:56:24 до 13:00:04 работал как `mesh_mode:"ordered"`, `role:"writer"` — ноль 503 на `/mcp` и `/healthz` за 10:00–13:00. В 13:00:04 старый процесс завершился по `context deadline exceeded`, в 13:00:05 стартовал новый (`NRestarts=0`, то есть явный перезапуск с root). Стартовые записи обоих запусков совпадают дословно; причина смены роли в журнале не видна — `/etc/gptadmin/gptadmin.env` доступен только root. Из трёх вокеров node-44 не резолвится с node-100, на node-88 есть только исполнитель (`gptadmin-node@admin-node-88`), поэтому выборы лидера недостижимы. С 13:00 в журнале 4× `POST /admin/api/node/drain` по ctl-токену — на узле идёт обслуживание (инициировано не этой сессией).
- **Воспроизведение:** `curl -sS -m 6 http://127.0.0.1:9001/healthz`; `journalctl --namespace application -u gptadmin-hub.service --since "13:00" | grep -c quorum_leader_unavailable`.
- **Место:** `go-hub/internal/hub/quorum_runtime.go:534` (`withQuorumAdmission`), `go-hub/internal/hub/quorum_mode.go:20`.

**node-88: «executor WebSocket is reconnecting»**

- **Симптом** (12:25–12:40, пока hub был writer): `tools/call exec` на `shell:admin-node-88` → 503 `executor WebSocket is reconnecting` (4 из 4 попыток), при этом `discover` показывает узел online, а `search` перечисляет всех детей node-88 в `missing` (AgentBrowser, RustDesk88, VibeServer88Local, airlock…).
- **Контекст:** узел на node-88 — сборка `acc711b8` («prefer explicit private writer route», 08:05), не предок hub-сборки `d844ee8d` (04:29). `gptadmin-node-autoupdate` на 88 в failed («quorum admission refused: quorum enrollment mismatch», «admission channel closed or invalid»). Остался failed unit `gptadmin-node@roomhaker-node-88.service` (опечатка в имени инстанса). С 13:00 журнал узла: `membership heartbeat failed … quorum_leader_unavailable` ×21 за 15 мин.
- **Место:** `go-hub/internal/hub/node_bearer_admission.go:381` (`502 auth_writer_transport`).

**Журнал hub: шторм и потеря ретроспективы**

- `storage mandatory data retained: protected_bytes=2529209654 … limit_bytes=524288000 over_budget_bytes=2004921654` — около 450 строк в минуту в ordered-режиме; лимит 500 МиБ превышен примерно в 5 раз (`go-shellmcp/internal/server/server.go:485`). После перезапуска 13:00 строка не наблюдается.
- `child_schema_failure … stage=remote_owner reason_code=auth_writer_transport upstream_status=502` — 178 за 15 мин; `… stage=local_reader reason_code=unknown upstream_status=0` — 140 за 15 мин (`go-hub/internal/hub/child_schema_direct.go:52`). Имена детей в строке нет, только `correlation_id`.
- Итого около 2 млн строк в сутки; журнал namespace `application` доступен только с 10:00 — разбор инцидентов старше примерно трёх часов невозможен (например, 401 на `server/discover` от ZCode в 03:17).

**FRP relay02 — бесконечный рестарт**

- `run_frpc_all.sh`: `frpc service for config file [/etc/gptadmin/frpc-relay02.toml] stopped` каждые ~2,5 с, стабильно ~240 на 10 минут за всё видимое окно журнала (10:00–13:13), каждый раз новый PID. Unit `gptadmin-tunnel-frpc.service` при этом `active running` с `NRestarts=0` и перезапускается вотчдогом ежеминутно (13:09:15, 13:10:15).

**MCP 2026-07-28 в ZCode**

- ZCode 0.16.9: сервер `gptadmin` в `~/.zcode/cli/config.json` закреплён как `"protocolVersion": "legacy"` (допустимы `legacy|auto|2026-07-28`); pin уже есть в бэкапе конфига от 21.10, 03.10 поля не было.
- Hub 1193 на точном современном формате клиента ZCode (envelope `_meta` + заголовки `mcp-protocol-version` / `mcp-method`) отвечает корректно: `server/discover` → `supportedVersions:["2026-07-28"]`, `tools/list` → 7 инструментов с `outputSchema`, `tools/call` → `resultType:"complete"` + `structuredContent` (проверено 12:57, пока hub был writer).
- В журнале ZCode (`~/.zcode/cli/log/zcode-2026-12-03.jsonl`) последние попытки современного подключения к gptadmin — 03:17 MSK: `Version negotiation probe failed: fetch failed` и `Version negotiation failed: the server requires authorization (HTTP 401)`. В современном режиме 401, 5xx и сетевая ошибка на пробе фатальны, отката на legacy нет. Причину того 401 по журналу hub установить нельзя (см. выше про ретроспективу); сам JWT действителен до 2031 года.
- **Расхождения:** `tasks/list` и `ping` → `-32601 method not found` при заявленном расширении `io.modelcontextprotocol/tasks`; запрос с envelope, но без заголовка `MCP-Protocol-Version` → 400 `-32020` (`go-hub/internal/hub/server.go:10160`). Реальный клиент ZCode в режимах `auto` / `2026-07-28` не проверен — hub ушёл в 503 в 13:00.
- Codex (`codex-cli 0.170.0`) содержит поддержку `2026-07-28` (`server/discover`, `Mcp-Method`) и ходит через `https://mcp.bezrabotnyi.com/mcp` с `gptk_`-токеном — то есть работает с hub в другой эре, чем ZCode (127.0.0.1:9001, legacy). Пока hub был writer, обе дорожки отвечали 200; при 503 от hub MCP-сервер gptadmin в Codex падает на старте. Прогон реального Codex не делался.

## 2026-12-07 — broad Hint-focused hub test has an unrelated log-hint failure

The requested command `cd go-hub && nice -n 15 go test ./internal/hub/ -run 'Hint|ContextPlugin|CodeMode'` fails in the existing `TestHubLogsHint` test at `go-hub/internal/hub/ai_ergonomics_test.go:68`. It expected `journalctl --namespace=application -u gptadmin-hub`, while the current `hubLogsHint` returned `journalctl --namespace=application -u codex-managed-runtime.service`. Reproduce with `cd go-hub && nice -n 15 go test ./internal/hub/ -run '^TestHubLogsHint$' -count=1`. The failure requires the test process to belong to a systemd cgroup whose path contains a .service unit: the implementation reads /proc/self/cgroup and selects that actual unit, while the old test hardcodes gptadmin-hub. Outside such a cgroup, the fallback matches the old assertion. Rechecked through GPTAdmin on 2026-12-08: the same assertion reports gptadmin-node@node-100.service. This is outside the contextual-hints change and was left untouched.
