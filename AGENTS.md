# GPTAdmin

## Один публичный репозиторий

Код живёт только в `megamen32/gptadmin_opensource`. Всё, что ты сюда отправил, сразу видно всем, и вернуть это нельзя: коммит, ветка, PR, issue и лог CI. Ключи, адреса, имена машин и заметки о чужих установках держи вне репозитория. Перед первой отправкой поставь [защиту](docs/RELEASE_WORKFLOW.md#защита-перед-отправкой). Приватный `megamen32/gptadmin` только заканчивает выпуск 1276, новую работу там не начинай.

## OAuth first connection, reconnect and delegation
The first OAuth connection on a fresh installation must allow a password-verified administrator to explicitly choose full owner access and use owner-authorized MCP operations without any preexisting MCP connection, linked owner or stored owner profile. Never grant this automatically.

After server-side administrator authentication, reconnect must let the owner explicitly select every existing profile, including full owner, independently for the application and for delegation. Never grant a selection automatically. Preserve server-side authorization, restricted/non-admin boundaries and revocation; the displayed summary must describe the effective granted rights.
Only a separate, explicitly confirmed full-owner delegation permits issuing a new owner connection with authority over profiles, roles and privileged connections. Never infer that consent from a profile name, full execution, registration or a requested role. Fence issuance and use by the current consent and selected revision. Keep Browser GrepMesh enrollment read-only and identity-pinned.

Общая карта компонентов и подтверждения: [экосистема](docs/ECOSYSTEM.md).
Сетевые пути, relay и границы overlay: [сеть приложений](docs/ECOSYSTEM.md#сеть-приложений-поверх-интернета).

## Компоненты

- [Hub](docs/components/HUB.md) — права, приём и маршрутизация без локального Shell MCP.
- [Shell MCP](docs/components/SHELL_MCP.md) — самостоятельный исполнитель команд.
- [Node](docs/components/NODE.md) — Hub и встроенный Shell MCP, участник сети.
- [GrepMesh](docs/components/GREPMESH.md) — поиск по разрешённым файлам и узлам.
- [mesh-core](docs/components/MESH_CORE.md) — основа распределённых вычислительных задач и размещения.
- [meshd](docs/components/MESHD.md) — сетевой демон идентичности, наблюдений и координации.
- [Approval для macOS](docs/components/MACOS_APPROVAL.md) — локальное подтверждение команды через Touch ID.
- [BezBrowser](docs/components/BEZBROWSER.md) — управление арендованной вкладкой браузера.
- [Agent Herder](docs/components/RELATED.md) — запуск и координация агентских сессий.
- [UserIO](docs/components/RELATED.md) — коммуникации и потребитель OCR.
- [Proxy Relay](docs/components/RELATED.md) — отдельная транспортная возможность.
- [Совместимость и версии](docs/components/VERSIONS.md) — проверенный набор и правила обновления документации.
- [Выдать полный доступ / admin false](docs/ADMIN_PROFILES.md#full-owner--admin-false--access-profile-denies--выдать-полный-доступ-runbook) — runbook: права читаются из хранилища при каждом запросе, форма записи full owner, почему после повышения читается admin false.

## Как писать код

- For non-repeatable writes, supply a unique operation key on the first call and reuse it for retries.

- Для новых файлов программного исходного кода публичный CI ограничивает размер 600 физическими строками; нижней границы нет. Действующие файлы и обнаруженные Git переименования не проверяются. Исключения: тесты, фикстуры, генерируемые файлы и vendored/third-party код согласно `tools/ci_test_shards.py`. Не добавляй пустые строки или код ради размера.
- Делегируя разработку, явно передавай этот контракт и функциональный стиль: чистые решения с явными входами времени, настроек и наблюдений, эффекты только в тонких адаптерах, сначала падающий black-box тест.

- Ядро, серверы и фоновые процессы — Go или Rust. Python — только обвязка вне ядра, стандартная библиотека, без новых зависимостей.
- Весь новый код GPTAdmin обязательно пиши функционально: решения — чистые функции с явными входами, включая время, настройки и наблюдения; файлы, сеть, БД, процессы и часы — на границах в тонких адаптерах.
- Меняя старый код, сначала зафиксируй существующий контракт тестом как чёрный ящик, затем постепенно отделяй затронутые решения от эффектов, сохраняя контракт. Не переписывай соседние модули заодно.
- TODO до 12 января 2027 включительно: подготовить поэтапный план перевода существующего кода на функциональный стиль; срок относится к плану, не к миграции.
- Node — один процесс. Hub отвечает за права, маршрутизацию и состояние задач, исполнитель — за выполнение и квитанции. Не дублируй очередь и историю.

## Reality-first testing

- All agent-facing functionality must work for low-capability, low-cost models, not only strong models. Follow the [cheap-model architecture and acceptance contract](docs/ENGINEERING_CONTRACTS.md#agent-facing-low-capability-model-contract).
- Model routing: use Luna for inexpensive checks; Terra for implementation, debugging and integration, including several focused corrections in the same session when needed. Use Astra only exceptionally for extremely difficult planning or writing workflows, then return execution to Terra. Preserve work and avoid duplicate runs.

- Критерий независимости: если заменить Python на Go или Rust, сохранив внешний контракт, тот же приёмочный сценарий должен пройти без изменений. Проверяй продукт через публичную границу, не импортируй его внутренние модули.

- [TDD обязателен: сначала black-box, затем unit](docs/ENGINEERING_CONTRACTS.md#tdd-black-box-first). До изменения реализации запусти тест наблюдаемого поведения и зафиксируй причину падения. Внутренние unit-тесты добавляй только после контрактного теста. Они его не заменяют. При передаче задачи требуй доказательство RED → GREEN.
- При конфликте теста с действующим принятым [ADR](docs/adr/README.md) замени только устаревшее ожидание тестом нового контракта, сохранив действующие гарантии: сначала black-box RED, затем реализация и GREEN; не ослабляй проверки и не возвращай отменённое поведение ради зелёного теста.
- Для чистых функций — таблицы входов и результатов без I/O. Для интеграции — изолированные данные, реальные процессы, запросы и проверка результата потребителем. Моки допустимы только для локальной логики.
- Acceptance and release gates must fail closed. Зелёная сборка, HTTP 200 и healthcheck не заменяют проверку сценария.
- Model-facing output defaults to the smallest complete, bounded result. Preserve business data, errors, incomplete indicators and authorized recovery handles; diagnostics are opt-in. Measure real wire bytes and verify both compact and full contracts.
- Operational output budgets and retention must have validated, discoverable configuration and explicit precedence; do not introduce hidden hardcoded limits or silent clamps. Preserve mandatory security ceilings and the Hub memory budget.

## Эксплуатация

- Готовые изменения сразу интегрируй, выпускай штатным путём и проверяй у потребителя. Отчёт исполнителя или отклонение одного кандидата не создаёт общего запрета. Для отложенной работы фиксируй конкретную причину и следующий шаг.

- Бюджет Hub — жёсткий предел 1 ГиБ. Ограничивай очереди и горячие данные, историю читай с диска порциями. Учитывай память внешних команд отдельно.
- При обновлении и откате сохраняй доступность: подготовь кандидата, передай трафик, проверь непрерывные запросы в CI. У состояния один писатель.
- Сохраняй чужую работу. Проверь итоговый коммит в `main`, установленную версию и реальный сценарий. CI запускается в этом репозитории.

## Релизы и CI

- После падения CI не перезапускай полный прогон вслепую. Найди первый реально упавший шаг и воспроизведи сбой узким детерминированным тестом. Подтверди RED на старом коде по нужной причине, внеси минимальный фикс и подтверди GREEN тем же тестом. Только затем запускай полный CI на итоговом коммите. Не ослабляй исходную проверку и не убирай нагрузку ради зелёного прогона. Если подтверждён внешний временный сбой, запиши доказательство перед повтором.
- Один релиз — одна ветка `release/<VERSION>`. Рабочие ветки отходят от неё и вливаются в неё, а не в `main`. Каждое вливание добавляет строку в `CHANGELOG.md`. Быстрый CI (~3 мин) идёт на `release/*`, полный — только на `main`. Порядок действий: [процесс выпуска](docs/RELEASE_WORKFLOW.md).
- Состояние выпуска — один реестр `.agents/tasks/release-<VERSION>.md`, он вне Git (строка = пункт: статус, доказательство, версия). Перед работой найди ключ пункта (`rg`); `VERIFIED` на той же версии не повторяй. Хэндов — ссылка на реестр. [Формат](docs/AGENT_LEDGER.md).
- AGENTS.md меньше 16 КиБ (`tests/test_agents_md_budget.py`): подробности — в docs и ссылкой.

Перед изменением соответствующей области открой [контракты проекта](docs/ENGINEERING_CONTRACTS.md): аварии, MCP, полномочия, топология, выпуск и приёмка. Архитектурные решения — [ADR](docs/adr/README.md).

- **ADRs:** yes — docs/adr

<!-- last-human-commit:begin -->
LHC is shared through the globally installed `last-human-commit` Agent Plugin.
Read its bundled `AGENTS.md` through the active native plugin/skill location;
resolve `common/` from that same package. Do not use the legacy
`~/.local/share/last-human-commit/current` store or copy LHC rules into projects.
For LHC changes use its `lhc-update-agents` skill and canonical LHC repository.
Infer the current work's owning project from the conversation and files being
changed. Keep its ToDo/tasks under that project's `.agents/`, even when this
session was opened elsewhere. Do not require a project-selection ritual.
<!-- last-human-commit:end -->

## Требования владельца — в WISHES.md

Услышал требование владельца об этом проекте — в том же ходу допиши его в [WISHES.md](WISHES.md) и сразу закоммить; путь в ветки — по [docs/RELEASE_WORKFLOW.md](docs/RELEASE_WORKFLOW.md) (обычно через `release/<VERSION>`, в `main` напрямую не пушить). Свои предложения пиши туда же, в отдельный раздел с именем автора. Репозиторий публичный: без секретов, адресов и личного. Roadmap строится из этого файла.
