# GPT Admin: новая веб-морда (admin-ui v2)

Исполнитель: ChatGPT. Заказчик и владелец: Никита. Макет согласован 09.12.2026.

## Актуальный статус API follow-up — 2026-12-12

Продолжение выполняется по проверенному плану API от 11.12.2026. Оно заменяет
первоначальные ограничения макета, запрещавшие новые серверные контракты:
изменение доступа теперь является одной условной серверной транзакцией,
а не парой запросов с компенсацией на клиенте.

| Поставка | Состояние | Подтверждение |
| --- | --- | --- |
| A | Выпущена | PR #245; консоль, поставка инструкций, root inheritance и честное покрытие ограниченного аудита |
| B | Нативная приёмка пройдена; готовится выпуск | Атомарный доступ, неизвестный ответ, условная отмена, OAuth revoke и inventory; [протокол проверки](../qa/admin-access-native-20261212.md) |
| C | Не завершена | Канонические машины, компактные задачи, атрибуция и условная остановка |
| D | Не завершена | Снимки ресурсов, страницы аудита, агрегаты и компактный обзор |
| E | Не завершена | Consent v2, lifecycle MCP и identity-bound selectors; существующее дерево OAuth сохранено |
| F | Не завершена | Каталог, доказанное использование/архивирование профилей и диагностика по требованию |

Исправления доступности входят в main: PR #247 различает недоступное хранилище
авторизации и действительный запрет; PR #248 обновляет соединение после неудачного
WebSocket upgrade. Публичный CI 1234: 40/40 jobs success, публикация success.
Оба рабочих Node обновлены до 1234 штатным updater с drain и проверкой ревизии.
После перезапуска writer reader сам восстановил связь; проверены новая команда,
старая квитанция и существующий OpenCode child. Временный 503 во время
восстановления явно отмечен и не выдаётся за отсутствие простоя.

## Материалы
- Макет: экспорт `GPT Admin - новая веб-морда макет.html` (вложение). Откройте его в браузере: на странице «Экраны» шесть артбордов, в режиме Play они кликабельны.
- Исходники артбордов: `docs/design/admin-ui-v2/*.dc.html`. Это HTML с inline-стилями и маленьким классом логики `renderVals()`. В них точные цвета, отступы, радиусы, тексты и поведение. Страницу «3 концепции» не реализуем.
- Текущий код: `admin-ui/` (React 19, TypeScript, Vite, Vitest). Вход в приложение — `admin-ui/src/App.tsx`, весь API — `admin-ui/src/api.ts`.

## Стиль
Светлый, в духе Apple. Фон `#F5F5F7`, белые карточки с радиусом 18px без рамок. Текст `#1D1D1F`, вторичный `#6E6E73`, акцент `#0071E3`. Шрифт: системный стек `-apple-system, "SF Pro Text", Inter, system-ui, sans-serif`, внешних шрифтов не грузить. Правило: показывать, а не рассказывать. Вместо абзацев пояснений используются бейджи, точки статуса, кольца, полоски и квадратики-сводки. Боковое меню из пяти пунктов: Обзор, Подключения, Профили, Машины и MCP, Журнал; внизу Настройки.

## Экраны и маршруты пользователя
1. **Обзор** (`Main.dc.html`). Вопрос экрана: «всё ли в порядке и что требует меня?» Четыре плитки: вызовы со спарклайном, отказы, кольцо машин в сети, полоса подключений по уровням. Блок «Нужно ваше решение» с одной кнопкой действия у каждой строки: отказы доступа, MCP, ждущие одобрения, старые профили. Сетка машин с загрузкой CPU и числом MCP. Список «Сейчас выполняется»: кто, какой инструмент, на какой машине, сколько идёт.
2. **Подключения** (`Connections.dc.html`). Вопрос экрана: «кто подключён и что ему можно?» Слева список подключений с плашкой уровня. Справа выбранное подключение:
   - четыре плитки уровня: Владелец, Работник, Только чтение, Свой. Нажатие применяет уровень сразу, появляется «✓ Применено · Отменить»;
   - «Где»: чипы машин (переключатели) и строка «Папки: все · Сузить»;
   - «Видит наверху»: чипы инструментов корня;
   - «Отказы за сутки» с причиной;
   - «Отключить подключение» (с подтверждением).
   Это главная боль: сейчас нельзя быстро привязать ChatGPT к owner-superuser и роли owner.
3. **Профили** (`Profile.dc.html`). Готовые уровни и свои профили. Справа редактор своего профиля:
   - чипы инструментов GPT Admin (нажатие разрешает, ★ выносит наверх);
   - дерево **машина → MCP → инструменты** под 66+ MCP: поиск, фильтр «Все / Разрешено / Наверху», по 6 MCP на машину и «Показать ещё», квадратики-сводка у машины;
   - галочка машины означает «вся машина, включая будущие MCP», галочка MCP означает «весь MCP, включая будущие инструменты»; частичный выбор показывается как indeterminate;
   - тумблер «Наверху» у MCP и у инструмента;
   - «25 старых тестовых · Убрать» (профили probe-, verify-, qa-, не использованные 30 дней).
4. **Машины и MCP** (`Host.dc.html`). Вкладки машин, три кольца (CPU, память, диск), «Сейчас выполняется» с кнопкой остановки, плотная сетка MCP с поиском, «Одобрить» у ждущих, «+ Добавить MCP» (из каталога / команда stdio / URL HTTP).
5. **Согласие OAuth** (`Consent.dc.html`). При подключении и переподключении клиент выбирает уровень доступа. По умолчанию для владельца это «Владелец». Если подключение повторное, показать прежний уровень.
6. `Scenarios.dc.html` — 20 сценариев приёмки, см. ниже.

Журнал и Настройки в этой задаче не перерисовываем: существующие экраны (activity, requests, console, jobs, audit, raw, settings, webhooks, instructions) переносятся под эти два пункта меню как есть, с новой оболочкой.

## Модель доступа в UI
Было семь слоёв (OAuth scopes, role, access_mode, approval_mode, targets/tools, tool_rules, read/write roots). В UI остаётся один выбор уровня и необязательное сужение.

| Уровень | role | профиль | access_mode |
|---|---|---|---|
| Владелец | owner | `owner-superuser` (есть) | full |
| Работник | client | `preset-worker`: все цели, кроме `control:*`, full | full |
| Только чтение | client | `preset-readonly`: все цели, readonly | readonly |
| Свой | client | любой свой профиль | из профиля |

- Смена уровня = `putClientBinding(id, profileId)`, затем `setClientRole(id, role)`. Если второй вызов упал, откатить первый и показать ошибку.
- Если `preset-worker` или `preset-readonly` нет, UI создаёт их через `putAccessProfile` с etag `*` при первом выборе.
- Сужение машин и папок пишет `allowed_targets` и `read_roots`/`write_roots` в профиль. Для встроенного уровня это означает: создать свой профиль-копию с суффиксом подключения и привязать его.
- OAuth scopes, approval_mode и tool_rules на основных экранах не показываем. tool_rules и instruction_set остаются в «Расширенных» внутри профиля.
- Поле `root_tools` («наверху») может ещё не поддерживаться бэкендом: его делает отдельная задача (`plans/gptadmin-root-catalog.md`). Если поля нет в ответе API, тумблеры и звёзды скрыть флагом.

## Данные
Все цифры в макете — примеры. Брать только из существующих эндпоинтов `api.ts`. Если для плитки нет источника (например, «Сейчас выполняется» по подключению), показать блок без данных с подписью «нет данных» и перечислить такие места в отчёте. Новых бэкенд-эндпоинтов в этой задаче не добавлять.

## Ограничения
- Новых npm-зависимостей не добавлять. Чистые функции отдельно от эффектов: преобразования данных (уровень ↔ role/profile, состояние дерева, сводки) вынести в чистые модули с тестами.
- Ширина от 390 px: меню складывается, широкие списки скроллятся.
- Доступность: настоящие `button`/`input`/`label`, `role="switch"`/`role="checkbox"` с `aria-checked` (`mixed` для частичного выбора).
- Тексты интерфейса на русском, как в макете.

## Приёмка
- `npm run build`, `npm test` и `npm run lint` в `admin-ui/` зелёные. Если в вашей песочнице их не запустить, мы прогоним их сами и пришлём ошибки следующим сообщением. Старые тесты обновлены под новую разметку, а не удалены.
- Новые тесты: смена уровня в один клик (bind + set_role, откат при ошибке); дерево профиля (вся машина, весь MCP, частичный выбор, фильтры); экран согласия выбирает уровень по умолчанию.
- Сценарии 1–18 из `Scenarios.dc.html` проходятся в собранном UI.

## Как сдавать
Результат — патч `git format-patch` от коммита `9c469e9` (main) или zip изменённых файлов `admin-ui/`, вложением в ответ. К нему короткий отчёт: что сделано, что не сделано, какие данные заглушены.


## API follow-up — delivery A (2026-12-11)

Integration base: `a2eee8ec3753b61c6f3a0244c366e2682ef68da9`.
Task branch: `fix/admin-ui-api-a-20261211`.

- API-11: serve the version-matched embedded Custom GPT document if the legacy public file is absent. The Node build rejects a missing or divergent source. This preserves the existing package file whitelist and update format. Distinguish missing/forbidden/network errors in UI.
- API-11: resolve the actual GPTAdmin systemd unit and namespace for both the hint and the bounded console. Only known GPTAdmin units are accepted. Unknown/unreadable journals are unavailable, not empty.
- API-04 (root portion): declare capability in the existing tool catalog and distinguish inherit, explicit list, and explicit empty list. Preserve the existing access policy and legacy server behavior.
- API-01 (minimum coverage portion): bounded audit pages are explicitly partial. The UI requires affirmative server coverage before it reports a complete time interval or exact zero. Stable snapshot/cursor, retention coverage, and server aggregates remain follow-up work.

Validation (2026-12-11): the integrated frontend suite passes 372/372 tests in 36 files with one worker; build and lint pass. The two slow interaction fixtures now exercise only the controls relevant to their assertions. Current-main backend regressions pass for the document fallback, journal source, bounded audit and root-catalog behavior; all seven build-provenance tests pass. A clean native package and live acceptance are the next gates. No production/browser acceptance is claimed by these component results.

The integration also includes ordered member connection ownership and one bounded authenticated bearer-snapshot refresh. The existing public CI builds the native artifact and exercises the member recovery fixture. API stages B-F remain separate work: atomic access assignment, compact fleet/jobs, complete audit/aggregates, native consent/approval actions, and profile lifecycle.

Native delivery-A acceptance on clean package f99c35def32baf652ea68f48392b309db0107795
(build 1225) passed: instruction bytes, root capability/inheritance, partial audit,
journal-unavailable semantics, and packaged frontend. The ordered and full browser
OAuth scenarios also passed; exact provenance is in
[ordered-member-recovery QA](../qa/ordered-member-recovery-20261211.md).
Production has independently advanced to 1229. Current-main integration, public CI,
and final installed-product acceptance are still required. Deliveries B-F remain open.

Candidate 1230 integrates main 73fc0ebd (production 1229). The verified clean
package passed native ordered outage/return, full browser OAuth and delegated
issuance; both browser scenarios are now required by the canonical public CI.
The instruction regression uses the embedded fallback contract and passes under
-race. Exact binary, package and fixture provenance is recorded in the existing QA
document. Public CI, PR integration and final deployment remain pending.
