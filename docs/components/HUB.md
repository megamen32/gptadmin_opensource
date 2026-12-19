# BezHands Server (Hub)

**Команды и кворум.** По [ADR 0005](../adr/0005-client-operation-records.md) Сервер держит активный маршрут в памяти. Кворум согласует управляющее состояние, но не переносит очередь, ключи операций или квитанции Shell. После смены лидера Сервер запрашивает результат у исполнившего Клиента с повторной проверкой прав. Если Клиент недоступен, чтение не запускает команду заново. Проверка: `tests/e2e/node/quorum_failover_run.py NODE PRIVATE_DIR --command-isolation` на трёх процессах Node.

**Повтор записи.** Задайте `idempotency_key` при первом вызове `mcp.tasks.start` и сохраните его. Если ключ не указан, Сервер создаёт его и возвращает в ответе. При явном повторе ключ остаётся тем же, а `taskId` может измениться: он адресует конкретную доставку. Читайте исходную квитанцию по исходному `taskId` без ключа. Обновление токена того же подключения сохраняет область повтора; другое подключение или другой исполнитель могут создать новую операцию.

**Назначение:** принимает запросы клиентов, проверяет их права, ведёт управляющее состояние и направляет задачи разрешённым исполнителям. Отдельный Hub не содержит встроенный Shell MCP и не выполняет пользовательские нагрузки локально; собственная серверная обработка к этому не относится.

**Исходник:** [публичный GPTAdmin](https://github.com/megamen32/gptadmin_opensource), этот репозиторий: [справка Hub](../HUB.md), [права и топология](../ENGINEERING_CONTRACTS.md), `go-hub/cmd/gptadmin-hub` и `go-hub/internal/hub`.

**Самостоятельное и встроенное использование:** отдельный бинарник Hub отделён от исполнителя; [Node](NODE.md) запускает Hub и Shell MCP вместе. Hub может маршрутизировать на удалённый или дочерний MCP, но присутствие маршрута не выдаёт клиенту разрешения.

**Интерфейс и доверие:** MCP/HTTP, профили, учётные данные, идентичность закреплённого исполнителя, очередь и квитанции проверяются на соответствующем маршруте. Роль writer в ordered-конфигурации относится к общим изменениям и не означает безусловный доступ ко всем машинам.
**Права и полный доступ:** если подключение читается как `admin false` или вызов отвечает «access profile denies», см. runbook [выдать полный доступ / admin false](../ADMIN_PROFILES.md#full-owner--admin-false--access-profile-denies--выдать-полный-доступ-runbook).
**Поиск целей:** `discover` и `mcp.discover` сначала учитывают точное совпадение, а в запросах из нескольких слов также находят разрешённые цели по отдельным значимым словам в имени или идентификаторе. Такой результат ограничен 20 целями и отмечается `truncated`, если есть ещё; права и маршрутизация вызовов не меняются.

**Версии и пределы:** общего отдельного release-тега Hub относительно Node данный снимок не доказывает; см. [матрицу](VERSIONS.md). Организационная иерархия из примера требует отдельного сквозного теста. При изменении admission, схемы MCP, прав или модели очереди обновить эту страницу, [контракты](../ENGINEERING_CONTRACTS.md) и матрицу вместе с тестом потребителя.

### Operational errors retained separately

The Hub writes HTTP 5xx and classified writer-bearer admission failures to
<code>ConfigDir/operational-errors/errors.jsonl</code>. Ordinary success
requests do not write to this store and normal service log rotation cannot
remove its contents. Each UTC JSON line has the service, an allowlisted
stage and reason, HTTP status, and a Hub-generated ID returned in
<code>X-GPTAdmin-Request-ID</code> on the failing response. It contains no
incoming trace/header values, routes, query strings, payloads, or credentials.
This is a local service-owner file, not a new HTTP endpoint.

The store keeps an active segment and one previous segment
(<code>errors.previous.jsonl</code>). Set
<code>GPTADMIN_OPERATIONAL_ERROR_SEGMENT_BYTES</code> to a decimal number
from 65536 through 67108864 bytes per segment; default 8388608. Invalid
values use the default and emit a warning. A smaller setting applies at
subsequent segment rotation. Only failure volume can exhaust this retention
budget. The service requires private directory and file permissions
(0700/0600); where these cannot be validated, it does not persist records.
Storage failures do not change the original HTTP outcome. A rate-limited
<code>operational_error_store write failed</code> message in the normal
service log gives the generated request ID, a safe reason (including disk full),
and cumulative failed writes since process start. This is not a substitute for collecting and monitoring
failure records across multiple hosts.
