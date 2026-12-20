# GPTAdmin: требования по областям

The release gate supports the current Node build and exactly one preceding published Node build with an official package. It selects that baseline automatically, ignoring draft and prerelease builds, and verifies the official package digest. It does not keep a fixed legacy baseline.

During rolling upgrades, clients may retry explicit not-executed drain or reconnect refusals and retryable owner-unavailable reads within the automatic updater's 165-second budget, with a fixed ceiling of 30 seconds after the writer reports healthy. A draining base older than the `executed` marker (before build 1248) omits it; its two fence details are produced only before dispatch, so such a refusal counts as not executed. A brief transport timeout, gateway error or reset permits a bounded retry only for a receipt read with the same already known TaskID; never retry policy, authentication or unknown-ID failures. Never replay a write whose outcome is unknown; each accepted write must still execute exactly once.

## Личные MCP владельца

Владелец подключает личный MCP один раз. Приложение с явно выбранным полным доступом владельца получает доступ к его машинам, инструментам и личным MCP через любой узел без повторной регистрации, отдельного профиля или прямой настройки приложения. Владение сервисом не зависит от OAuth-подключения, сессии, приложения или ведущего. Исполнитель не может назначить себе владельца через heartbeat.

Добавление сервиса и изменение его инструментов автоматически обновляют каталог. Общий поиск и поиск по цели показывают одинаковые доступные инструменты этого сервиса. Выдача и отзыв действуют на следующие запросы уже открытых сессий, включая управляемые подключения и кеши. Смена ведущего сохраняет эти свойства. Проверять через discover → search → schema → exec из нового и открытого клиента, включая отказ чужому профилю и после отзыва.

## Agent-facing low-capability model contract

Every agent-facing capability must be usable by low-capability, inexpensive models, not merely by strong models. Design the public discovery, instructions, tool descriptions, schemas, calls, responses and recovery path as one coherent consumer experience: an ordinary request must lead to the intended authorized outcome without hidden knowledge, internal identifiers, special prompting or an escalation to a stronger model. Reuse existing interfaces, preserve existing access boundaries and errors, and prefer the smallest complete context and results over verbosity; never hide a denial, incomplete result, recovery handle or business data to save tokens. Other component and release documents link to this contract rather than duplicating or weakening it.

**Model routing.** Use Luna for cheap checks. Use Terra for implementation, debugging and integration; make multiple focused corrections in the same session as needed rather than escalating by retry count. Astra is exceptional, only for extremely difficult planning or writing workflows; execution then returns to Terra. Keep existing work and checks, avoid duplicate runs, and do not switch a running session away from the owner's chosen model.

**Observable black-box acceptance.** For each agent-facing capability and material discovery or presentation change, exercise representative success and denial scenarios with Luna or an explicitly identified equivalent low-capability model, through the supported public consumer interface and isolated inert data or authorized test resources. The acceptance evidence must include:

1. A fresh, minimal clean context containing the actual mandatory instructions and effective tool schemas, with no prior solution, leaked fixture identifiers, hints, model-specific coaching or extra tools. Give an ordinary user's task, not a prescribed call sequence. Record the model, interface, context and limits; do not strip security rules to manufacture a pass.
2. The model's actual tool calls, arguments, responses, errors and call count from discovery through both the intended action and an independent consumer readback of the outcome. Validate the target, completion and result; a selected tool, successful listing, HTTP status or receipt alone is not completion. Test unauthorized targets and actions separately and prove denial without dispatch or side effect. Account for failed, retried and recovery calls.
3. Actual provider-reported input and output tokens for the complete task, including instructions, tool schemas, arguments and results, with cached input/read/write reported separately and without double counting. Record total calls, errors, incomplete outcomes and completion. State unavailable usage or tokenizer information rather than estimating it as actual; a local tokenizer or byte count is a clearly labelled proxy only. Report baseline and changed variant under comparable conditions, not a saving inferred from first choice or partial context.

Driver-only simulation, synthetic routing tests, catalog snapshots, text-only answers and strong-model success are useful diagnostics but **are not model acceptance**. If the supported isolated model/tool loop or usage accounting is unavailable, the gate remains unproven: report the exact missing evidence rather than claiming completion. No production data, real people or money participate in testing.

## TDD: black-box first

Критерий приёмки проекта — **заменяемость реализации**. Если переписать продукт с Python на Go, затем на Rust, сохранив внешний контракт, входы, шаги и проверки того же сценария остаются неизменными. Внешняя обвязка может указать другой исполняемый файл или адрес. Не привязывай сценарий к внутренним функциям, таблицам или порядку внутренних вызовов.

Например, для CLI запусти программу и проверь код выхода, вывод и обещанный эффект. Для MCP отправь запрос через протокол и проверь результат на стороне клиента. Успешное обнаружение инструмента не доказывает, что команда выполнилась. Unit характеризует масштаб теста, black-box — способ проверки. Тест публичной функции может быть обоими, но сам по себе не доказывает переносимость сценария всего продукта.

Обязательный порядок для разработчиков и агентов, в том числе при делегировании:

1. **Сначала black-box.** Для новой функции или исправления до изменения реализации напиши и запусти тест на границе, где потребитель видит результат. Задай вход и проверь ответ, ошибку или побочный эффект. Зафиксируй RED: тест падает именно из-за отсутствующего поведения или воспроизводимого дефекта, а не из-за сломанного стенда.
2. **Затем unit-тесты**, если нужно разобрать внутренние решения или граничные случаи. Они дополняют исходный сценарий, а не заменяют его. Для чистой функции тест её публичного контракта сам может быть black-box. Для ошибки интеграции проверки одной функции недостаточно.
3. **GREEN и рефакторинг.** Внеси минимальное изменение, повтори исходный тест без ослабления ожиданий, затем проверь затронутые сценарии. Сохрани в отчёте команду и наблюдаемый результат до и после. Тест должен переживать замену реализации.

При рефакторинге без изменения поведения сначала зафиксируй существующий контракт проходящим black-box тестом. Не создавай искусственное падение.

## Node release retention

At most five distinct complete managed Node releases may exist per node,
including active, previous, candidate, and any release required for recovery.
Aliases of the same verified release count once. Before materializing a sixth,
the lifecycle owner must prove which complete managed releases are unreferenced
by running processes, rollback, recovery and explicit pins; only those may be
pruned. If no safe slot is provable, staging must fail closed. Interrupted
cleanup must remain recoverable and must not damage protected releases.

The shared `.lifecycle.lock` covers install, update, rollback, primary adoption
and bootstrap. Writers of pins must use that lock too. Pin a release via a
symlink under `pins/` beside `current`. A legacy switch interrupted with
`pending-previous` requires reconciliation before staging again. Never clear
that pin on age alone. A full package counts by canonical manifest digest
after file verification; a binary-only adoption snapshot is protected and
counts separately. Archive checks extract only the needed helper/component
files. A `.pruning-<digest>-<slot>` rename records interrupted cleanup: the
next reservation checks surviving files and references again, removing the
manifest last. Unknown contents or inaccessible process evidence block pruning.
Install and update check for 500 MiB free before reservation; the auto-updater
also requires 512 MiB on its state filesystem before release selection. These
are existing minimum-free checks, not a guarantee that extraction will fit;
low space refuses the operation rather than triggering retention cleanup.
Bootstrap has no separate disk-floor check in this path.

Открывайте раздел перед изменением соответствующего компонента. Общие правила — в [AGENTS.md](../AGENTS.md).

<!-- owner-working-product-first:begin -->
## Priority 0: functional product before plan completion

For GPTAdmin's ШТАТНО incident workflow, protect the already working path: Notice Place incident → serious-impact decision → one authorized Herder AI session + autopilot → optional Telegram question and same-session answer → independently verified restoration → incident resolution.

- A regression in this path is higher priority than new plans, refactors, broad audits or a green test suite. Restore the working production path by a minimal scoped fix or safe rollback before doing unrelated work.
- An incident-agent task is complete only after the owned fix is published and deployed, the installed executable/config version is verified and an isolated real end-to-end incident demonstrates its intended effect. Webhook accepted, shell exited zero, HTTP 200, mocks and plan checkboxes alone do not establish recovery.
- Keep security gates and owner STOP; repair config/credential mismatches without removing authorization or exposing secrets. Do not replay accepted, unknown or historical failed incident launches in bulk. Test only the changed behavior and a narrowly scoped, automated QA scenario without human phone calls or owner-assisted steps. If a transition fails, fix that transition instead of growing the testing plan.
<!-- owner-working-product-first:end -->

<!-- owner-mcp-modernization:begin -->
## MCP: этапы перехода и совместимость (владелец, 2026-11-06)

Code Mode must expose every externally permitted MCP capability, including exact
schema discovery and inspection, under the same caller and without broadening
permissions. Recursive Code Mode execution is forbidden. Exact lookup preserves
declared input and output schemas; compact listings stay compact. Missing output
schemas are unknown, not invented, and schema hashes remain optional.

Владелец называет актуальный протокол «MCP 2.0», а старых клиентов —
«legacy 1.0». Для точной реализации использовать датированные версии MCP:
зафиксированный ориентир — спецификация `2026-07-28`; перед началом работы
сверить её с последней официальной стабильной редакцией и явно записать
выбранную версию. Это обозначения этапов, а не доказательство существования
официальной версии протокола 1.0 или 2.0.

**Начало реализации:** по новому прямому поручению владельца работа начата
6 ноября 2026 года; ранее планировалось 13 ноября. Если в
проекте уже идёт работа в этой области, сначала проверить её владельца,
состояние и совместимость с этой спецификацией; не перезаписывать её.

### Этап 1. Современный MCP — приоритет

1. Сверить спецификацию, обязательные требования и опциональные расширения с
   реальным Hub, Node и поддерживаемыми клиентами. Отдельно учитывать входящие
   клиентские подключения и исходящие подключения к дочерним MCP. Заявлять
   только проверенные возможности; неподдерживаемые методы не выдавать за
   работающие. Вести матрицу версий, возможностей и результатов проверки.
2. Сделать стандартное расширение `io.modelcontextprotocol/tasks` основным
   публичным контрактом асинхронных операций, где это соответствует MCP.
   Проверить объявление capability и согласование клиента, создание задачи,
   получение состояния и результата, обновление требуемого ввода, отмену,
   ошибки, истечение и сохранность состояния после перезапуска. Сопоставить
   внутренние задания и их владельца с MCP Tasks: использовать один источник
   истины и адаптеры, сохранить действующие ID, права, историю и семантику;
   не создавать параллельную независимую систему задач и не удалять данные.
   Поддержку объявлять только для реально реализованных сценариев.
3. Реализовать подписки `subscriptions/listen` и поддерживаемые типы событий
   согласно выбранной спецификации и расширению Tasks. Проверить объявление
   возможностей, согласование типов, доступ и изоляцию клиентов, доставку
   событий задач и изменений списков там, где они поддерживаются, поведение
   при переподключении и разрыве, отмену и очистку ресурсов. Не обещать
   гарантию доставки или воспроизведение событий без их реализации и проверки.
   Подписка — приоритет вместе со стандартными задачами.
4. Проверить transport, потоковые сообщения и длительные операции на реальных
   клиентах, включая отмену, таймауты и ограничение буферов. SSE в частном
   `/exec/live` само по себе не доказывает потоковую поддержку MCP.
5. Для больших результатов предусмотреть ограниченный ответ, выборочное чтение
   и поиск с явной полнотой или усечением, лимитами, временем жизни и
   изоляцией доступа. Использовать стандартизованные MCP-возможности там, где
   они применимы; специфичное для GPTAdmin хранилище обозначать отдельно.
   Не обещать, что весь документ никогда не загружается в память или контекст,
   пока это не подтверждено измерениями.
6. Измерить RAM, CPU, размер данных и задержки на Hub и клиентской ноде,
   включая узел с 1 ГиБ RAM. Установить и проверить явные ограниченные
   бюджеты очередей, подписок и результатов без ухудшения существующих задач.
   Максимальную эффективность не объявлять без воспроизводимых измерений.

### Этап 2. Legacy MCP 1.0 — поддержка и миграция

- Поддерживать существующих внутренних legacy-клиентов минимум до 6 мая 2027
  года **и не менее шести месяцев после доступности проверенного современного
  пути для соответствующих клиентов**, если это позднее. Для конкретных
  deprecated-возможностей также соблюдать применимый официальный срок;
  релиз MCP от 28 июля 2026 предусматривает минимум 12 месяцев для указанных
  в нём возможностей, то есть не ранее 28 июля 2027 для них. Это не общий
  официальный дедлайн отключения всех старых версий.
- Реализовать единое внутреннее поведение задач и событий с адаптацией к
  согласованной версии клиента. Формат и методы ответа должны соответствовать
  версии, возможностям и транспорту клиента; не выдавать одинаковый wire-ответ
  там, где протоколы требуют разных форматов. Старый клиент не должен терять
  результат, доступ или историю из-за миграции.
- До удаления каждого legacy-пути составить перечень потребителей, обеспечить
  им рабочую замену, проверить реальные подключения и договорённый срок,
  уведомить владельцев и предусмотреть обратный переход. Не удалять `initialize`,
  старый SSE или адаптеры по одному признаку «legacy»; не удалять рабочие
  механизмы авторизации. По истечении срока удаление — отдельное решение на
  основании фактической миграции, а не автоматическая команда.

**Приёмка:** проверить реальный установленный артефакт и обычные пути новых и
legacy клиентов: задача от создания до результата и отмены, событие подписки,
переподключение, разграничение доступа, большой результат и измеренная нагрузка.
Раздельно фиксировать ревизию исходников, сборку, установленную версию и
результат клиента. Моки и HTTP 200 не являются подтверждением всего сценария.
Официальные источники: https://modelcontextprotocol.io/specification/2026-07-28,
https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks,
https://blog.modelcontextprotocol.io/posts/2026-07-28/.
<!-- owner-mcp-modernization:end -->

<!-- owner-node-composition-boundary:begin -->
## Node: единый процесс с разделением ответственности (владелец, 2026-11-10)

GPTAdmin Node объединяет Hub и локальный клиент-исполнитель в один процесс
для развёртывания и управления ролью при failover. Встроенный импорт
`go-shellmcp/runtime` — штатная архитектура; отдельный рабочий сервис ShellMCP
для локального исполнителя ноды не требуется. Историческое имя библиотеки
не означает, что Hub и исполнитель снова должны работать раздельными демонами.

- **Hub** владеет авторизацией и политикой доступа, маршрутизацией, допуском
  задач, их единственным состоянием, историей и событиями.
- **Клиент-исполнитель (`go-shellmcp`)** исполняет разрешённые команды и
  файловые операции, управляет дочерними процессами и отменой, применяет
  локальные ограничения доступа и доставляет результаты через существующий
  механизм квитанций/outbox.
- **Node (`go-hub/internal/node`)** связывает эти компоненты, listener,
  регистрацию локального исполнителя и их жизненный цикл. Не переносить сюда
  бизнес-логику Hub или исполнителя и не создавать вторую очередь, историю
  задач либо независимый источник истины.

При изменении роли Hub, failover, обновлении и восстановлении сохранять эти
границы: единая упаковка не смешивает полномочия компонентов и владельцев
задач. Проверять путь через реальные API/очередь и авторизацию; локальный
импорт не разрешает обходить их прямым вызовом исполнения.

Обслуживание собственной ноды выполнять штатным контроллером из native shell
или отдельного systemd unit с release lease, проверкой текущей ревизии и
квитанцией результата. Цепочка `stop; ...; start` внутри останавливаемого
исполнителя может уничтожить команду до обратного запуска. Порядок и границы
проверки: [GPTADMIN_SELF_MAINTENANCE.md](GPTADMIN_SELF_MAINTENANCE.md).
<!-- owner-node-composition-boundary:end -->

## Architecture invariants

For an addressed command the executor alone owns admission, execution state and the durable outcome. A Hub may relay and cache a receipt but cannot infer completion from a disconnect. During an executor update, close admission locally and account for accepted polls, callbacks and pending results there. No remote writer approval or cluster-wide pause is required for this decision. Ordered changes to shared state remain separate.

- GPTAdmin node-100 production authority is Order It ID (ordered mesh), not Raft. Verify `mesh_mode` and `ordered` at the live `/healthz`, the supervised `meshd` process, and the affected real consumer flow; `/version` capability flags or `quorum` package names do not establish active authority. See [Ordered mesh](ORDERED_MESH.md). Do not merge or deploy the paused Raft transient-auth experiment, switch the production authority mode, or route around it to certify recovery.
- Architecture decisions are recorded in [docs/adr/](adr/README.md).
- GPTAdmin Node is the unified control plane, router and embedded executor.
  Its role is selected by configuration.
- Standalone ShellMCP is a separate `go-shellmcp/` executor-only product.
  It can be managed, but it can never manage anything because control-plane
  code is absent from its binary, not merely disabled by configuration.
- A fresh full install is one unified Node. A separate Hub plus ShellMCP is a
  historical migration layout and is not an install-flow option.
- Keep physical artifact, network topology and authority as independent axes.
  Peer, central, nested and standalone links use the same general mechanism.
- `access_profiles` with `plan_tree`/`apply_tree` and `GPTADMIN_NODE_PEERS`
  already provide delegated authority and peer routing. Do not invent modes.
- Agent setup is MCP-first. Explain cause and next action, with a ready
  command or link where possible.
- Shell isolation also depends on execution policy and the operating system
  when arbitrary network-enabled shell access is allowed.

<!-- owner-topology-rollout:begin -->
## Installation, topology and authority

- Install the unified `gptadmin-node` for a host that accepts clients or routes requests. Use standalone ShellMCP for a managed executor. Both use the existing Go executor, task queue and receipt format.
- Keep the installation role, membership topology and operator permissions independent. A peer link or a queue credential grants no authority to publish shared instructions or to change another operator's access. Enrollment must use device-scoped credentials. Updates retain the role and identity selected at installation.
- A self-hosting agent should discover the supported choices through MCP, map the operator's intent to the installed version and OS, apply it through authorized interfaces, and verify the effective access using the caller's credential.
- For each proposed Raft dependency, identify the shared record and the invariant it protects. Local execution and result retrieval belong to their owner. Check allowed operations during a control-plane outage, including how authorization freshness, revocation and uncertain delivery are handled.
- Test organizational hierarchies with a parent, at least two sibling groups and an executor. Changes to delegated authority must stay within the parent's scope. Check effective permissions after removing or moving a group.

See the [deployment roadmap and acceptance criteria](TOPOLOGY_ROADMAP.md).
<!-- owner-topology-rollout:end -->

## Single-history completion

A GPTAdmin change is complete only as one reviewed history. Before declaring a task done, inspect the whole current dirty tree and relevant recent history, including changes left by other agents or earlier work. Test the integrated state, then commit the agreed complete tree, push that commit, deploy that same commit, and validate the live product. Do not silently leave files uncommitted merely because the current agent did not author them. If an existing change cannot be understood or safely validated, stop and report that blocker instead of creating a partial history.

## Reality-first testing

Mocks, fakes, stubs, simulated services, fake health responses, and monkeypatched
process/network boundaries are allowed only for narrow unit tests where the claim
is explicitly limited to local logic. They are never acceptable evidence that a
runtime, integration, installation, update, failover, deployment, or release
works.

For every user-visible or cross-component claim, prefer the real executable path:
real candidate artifacts, real installer, real service manager, real processes,
real protocol/authentication flow, and a harmless real operation whose output or
side effect is verified. A green status, HTTP 200, process existence, schema
listing, mocked response, or fake transport is not proof of end-to-end behavior
when a real execution can be performed.

Acceptance and release gates must fail closed when the real path cannot be
exercised. Never replace an unavailable real dependency with a fake and then
report the corresponding integration as verified; report the gap instead. Use a
test double only when exercising the real dependency is impossible or would be
destructive, and keep that test explicitly below the acceptance/release layer.

## Public mirror CI

- GitHub Actions must remain disabled in the private repository. Never dispatch private CI or release workflows. Use only the sanitized public repository for CI and release builds.
- Every push targeting private `main` (including from linked worktrees and explicit HEAD/refspec pushes) runs the local `.git/hooks/pre-push` publisher,
  which creates a sanitized snapshot in `megamen32/gptadmin_opensource`
  (`.gitpublic/config`, `push_branches = main`).
- GitHub Actions and CI are enabled in the public mirror. Check CI runs in
  `megamen32/gptadmin_opensource` after a push; this is independent of Actions
  settings in the private repository. The private sync workflow is deliberately
  excluded from the mirror because the publisher token has no workflow scope.

For scoped curl transfers through GPTAdmin, see [File sharing](FILE_SHARE.md).

<!-- owner-rule:functional-style:2026-12-10:begin -->
## ПРАВИЛО ВЛАДЕЛЬЦА: функциональный стиль (functional core, imperative shell)
Действует для всех агентов и воркеров (Claude, Codex, OpenCode, ChatGPT) и для нового кода во всех репозиториях проекта; в herder это прежде всего Rust (`crates/herder`).

1. Решения (отмена, повтор, маршрут, fallback, парсинг, классификация ошибок, состояние, выбор следующего шага) принимают чистые функции: данные на входе, значение-решение на выходе. Без I/O, без чтения часов и окружения, без случайности внутри. Время (`now_ms`), конфигурация и наблюдения передаются аргументами.
2. Эффекты (процессы, сеть, файлы, БД, браузер, время, случайность, логи) живут только на краях в тонких адаптерах: прочитать -> вызвать чистую функцию -> применить результат. Адаптер не содержит ветвлений бизнес-логики.
3. Каждая чистая функция покрыта юнит-тестом без I/O: таблица входов и ожидаемых результатов, без tempdir, сети, процессов, `sleep` и фейковых таймеров.
4. Интеграционные тесты с настоящими процессами, сетью или файлами минимальны, по одному на сквозной путь. Каждый использует свой уникальный временной каталог (никаких общих путей), не зависит от порядка и не опирается на таймауты как на синхронизацию.
5. Правя старый код со смешанной логикой, сначала вынеси решение в чистую функцию за прежним интерфейсом, зафиксируй текущее поведение тестом, затем меняй. Одно правило за изменение.
6. Новый код, нарушающий это правило, не мержим. Исполнитель обязан передать это правило каждому своему воркеру в брифе. Подробности и список долга: https://github.com/megamen32/agent-herder/blob/main/docs/functional-core.md и https://github.com/megamen32/agent-herder/blob/main/docs/plans/functional-refactor.md
<!-- owner-rule:functional-style:2026-12-10:end -->
