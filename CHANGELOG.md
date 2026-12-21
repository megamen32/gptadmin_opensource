# Changelog

All notable changes to GPT‑Админ are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.2.7.1] — не выпущен

- В Go-приложение можно встроить локальный исполнитель ShellMCP и клиент MeshD в одном процессе. Сопряжение клиента не открывает удалённый доступ к локальным инструментам.
- Стенд из трёх серверов проверяет чтение через резервный узел при выключенном основном и возврат управления после запуска.
- При потере ответа ведущего входной узел один раз повторяет чтение его состояния в пределах прежнего срока, до передачи пользовательской команды.
- Пример Go SDK собирается в отдельном проекте без исходников Hub и без его локальных зависимостей.
- Go-приложения могут принять приглашение и подключить MCP через локальный MeshD без запуска CLI и записи настроек на диск.

- Повторную проверку коммита можно начать сразу после появления итогового результата: к этому моменту предыдущий запуск уже освободил блокировку.
- После временной недоступности личного MCP следующий запрос каталога открывает новое соединение, когда исполнитель подтвердил закрытие сбойного. Исходная команда не повторяется.
- Добавлена воспроизводимая проверка модели прав, смены координатора и повторной доставки команд в TLA+.
- При остановке узла открытые подписки на каталог, задачи и ресурсы закрываются сразу, чтобы обновление не ждало истечения срока подписки.

## [1.2.7.0] — 2026-12-21

- При чтении квитанции Hub дожидается ответа исполнителя в пределах срока запроса. После подтверждённого отказа от слишком большой команды исполнитель сразу возвращается к очереди.
- В автономном ShellMCP можно разрешить замену файла в выделенной папке по ожидаемой контрольной сумме. Перед записью исполнитель повторно проверяет подписанные права и полномочия координатора.
- Если личный MCP временно отклонил авторизацию при чтении каталога, после закрытия сбойного подключения следующий запрос владельца создаёт новое. Повторять вход в Hub не требуется.

## [1.2.6.9] — 2026-12-21

- При смене ведущего входной узел даёт локальным данным время догнать сеть в пределах прежнего таймаута, прежде чем выбирать маршрут запроса.
- При чтении инструментов личного MCP ведущий различает отказ авторизации, смену или закрытие подключения, истечение допуска и нехватку свободных подключений.
- После передачи управления прежний ведущий отклоняет новую команду до постановки в очередь, которую удалённый исполнитель уже не опрашивает.

## [1.2.6.8] — 2026-12-21

- Если команда отменена до отправки исполнителю, панель сразу показывает результат отмены, не ожидая отсутствующей записи у исполнителя.

## [1.2.6.7] — 2026-12-21

- После успешного чтения схемы поиск сразу видит инструменты восстановившегося подключения, не дожидаясь истечения срока старой ошибки.

## [1.2.6.6] — 2026-12-21

- Пользовательскую установку Full можно подключить как ведомый узел в два шага. При сбое проверки исполнения прежняя служба восстанавливается.

- Перед проверочной командой установщик повторно сверяет отпечаток исполнителя с регистрацией на ведущем узле.

## [1.2.6.5] — 2026-12-21

- При смене ведущего узлы сохраняют закреплённый источник прав OAuth для личных инструментов и снимков доступа.

## [1.2.6.4] — 2026-12-21

- Запрос OAuth дожидается завершения записи прав на ведомом узле, а при неудачной записи доступ остаётся закрытым.

- Туннель ведомого узла сохраняет HTTPS для OAuth при отдельном публичном адресе парка.
- Одновременные запросы разделяют текущую проверку одного узла, чтобы недоступная машина не занимала все соединения MeshD.
- Ведущий передаёт резервным узлам подтверждённую привязку личного MCP к владельцу вместе с регистрацией исполнителя.

## [1.2.6.3] — 2026-12-21

- Публичный Hub проверяет ведущего без ожидания записи истории команд и сохраняет время на финальную проверку при недоступном узле.

- Реестр команд показывает Zed в обеих командах подключения клиента.
- Проверка обновления Full не копирует сокеты и рабочий состав MeshD. Пробный исполнитель использует отдельное имя, даже если в реестре осталась запись прошлой проверки.
- Пакеты macOS для Apple Silicon и Intel включают GrepMesh и ripgrep. Подключение Zed сохраняет комментарии, вложенные профили и другие настройки.

## [1.2.6.2] — 2026-12-21

- Ведущий сразу продлевает связь с активными узлами, но объединяет запись одинаковых сигналов в один снимок за интервал. Изменения прав и остановка узла сохраняются сразу.
- После повторного подключения узла его отключённые регистрации больше не блокируют команды и вызовы дочерних MCP действующего исполнителя.
- Краткий и отфильтрованный поиск серверов больше не ждёт записи состояния участников сети ради скрытых сведений о топологии.
- Исполнитель отклоняет повтор с изменённым порядковым номером, пока в журнале есть запись этой операции в том же потоке.
- В режиме нумерованных команд Hub читает закреплённые идентификаторы исполнителей из настроек. Повторяющиеся ключи отклоняют весь список.
- `exec` с `check: {id}` проверяет сохранённую квитанцию файловой операции без повторного запуска. При отсутствии подтверждения возвращается `unknown`.
- При замене файла исполнитель сверяет хеш после подготовки новой версии. На Linux и macOS одновременные замены через File MCP используют общую блокировку каталога.
- Полные схемы Hub и ShellMCP показывают класс эффекта и необходимость координатора. Для внешних инструментов класс по умолчанию неизвестен. Краткий каталог не вырос.
- Перед обновлением проверка публичной схемы учитывает настроенный сетевой адрес ведущего, сохраняя проверку TLS по имени сервера.
- Проверка обновления ведомого узла использует зарегистрированный адрес ведущего и локальную квитанцию исполнителя с контрольным выводом команды.
- При обновлении ведомого узла без локальной остановки очереди установщик ждёт подтверждения от текущего ведущего и завершения работы на самом узле.
- Поиск по описанию ставит точное имя инструмента с пространством имён первым: «поставить публикацию на завтра» находит планирование, а не список отложенных.

## [1.2.6.1] — 2026-12-20

- Исполнитель больше не удаляет свежие квитанции результатов при нехватке места: чтение итога сразу после команды не завершается ошибкой «владелец недоступен».

- Ведомый узел один раз повторяет допуск у ведущего, если прежнее постоянное соединение уже закрыто.

- Ведущий выдаёт адрес личного MCP без состояния на зарегистрированном удалённом узле кворума. Замена исполнителя делает прежнюю привязку недействительной.

- При точном поиске своего личного MCP на локальном исполнителе полный OAuth-владелец получает адрес управляемого подключения без назначения дополнительного профиля.

- Для уже знакомых узлов MeshD команды `invite` и `pair` сохраняют подключение к сервису по одноразовому приглашению. Обе стороны показывают три слова для сверки.

- Кандидат сообщает версию 1.2.6.1. Проверка OAuth проходит через настоящий исполнитель и две страницы каталога личного сервиса с ответами JSON и SSE в новом и открытом клиентах.

- При установке личного MCP администратором через ведущий узел запись о владельце создаётся автоматически до передачи запроса исполнителю.

- Исправили поиск и обновление каталога личных HTTP MCP для владельца после повторной авторизации. Ведущий принимает привязку личного сервиса к подтверждённому исполнителю от администратора.

- Для заранее подключённых сервисов `connect машина/сервис` отправляет MCP-запросы через локальный MeshD по iroh без Hub, с отдельным идентификатором каждого запроса.

- Добавили `connect` в перечень команд и адаптер stdio в проверку сборки из минимального набора файлов. Стенд обновления явно сообщает роль ведущего.

- Объединённый Node на Linux запускает подходящие журналируемые shell-команды в отдельной пользовательской службе systemd и восстанавливает итог после остановки исполнителя.

- Сборщик частей выпуска проверяет архивы без загрузки модуля публикации канала.

- Обновление Full на ведомом узле проверяет локальный приём команд, активные вызовы и очередь результатов у встроенного исполнителя. Для старых версий без подтверждения локального приёма остаётся отказ.
- Команда `connect машина/сервис` открывает сохранённое управляемое HTTP-подключение через MCP stdio.

- Таймеры Linux и macOS на канале fleet сверяют текущий и следующий по номеру выпуск по ленте и манифестам GitHub без обхода всей истории. Пропуск версий по одной ленте запрещён.
- Сверка уже установленного Full на ведомом узле больше не требует остановки ведущего. Для смены версии проверка координации остаётся обязательной.

- В изолированной проверке MeshD после обрыва ответа и перезапуска возвращает исходную квитанцию без повторного выполнения команды. Штатный режим пока не меняется.

- В списке исполнителей показывается версия, которую сообщил ShellMCP, а не версия Hub. Для отключённого исполнителя она отмечается как последняя известная.

- В списке серверов версия ответившего Hub показана отдельно от версий ShellMCP. При сбое обновления данных предыдущая версия отмечается как последняя известная.

- Если предварительный план автообновления не построился до начала установки, обновлятор сохраняет причину отсрочки и повторяет проверку на следующем тике. Блокировки восстановления после начатого обновления остаются в силе.

- curl-bash установщик отклоняет неподдерживаемое явное действие до скачивания или замены локального CLI.

- ShellMCP отличает 401/403 при опросе очереди от отсутствия поддержки очереди. Журнал сообщает этап и статус без сырого ответа Hub.

- Добавлена отдельная проверка пары Full и Node перед повторной установкой. Она подтверждает пакеты и не запускает установку.
- Публикатор может явно использовать подготовленное локальное хранилище канала. Стандартная публикация и установленное автообновление пока работают по прежнему пути.

- `node join` для установленного Full Node в пользовательском режиме теперь явно сообщает об отсутствии поддержки до отправки grant и изменения identity. Системный режим не меняется.

### Запланировано, ещё не реализовано

- `full-user-node-join`: подключать встроенный исполнитель из пользовательского Full через штатный одноразовый grant владельца writer; готовить identity отдельно, применять только после подтверждения grant и совместимости релизов, проверять работу службы и выполнение разрешённой команды.

- `legacy-updater-bootstrap`: отдельно проверить на изолированном узле путь от старого обновлятора: 1.2.5.0 → 1.2.5.1 → 1.2.6.0 → 1.2.6.1, по одному выпуску. До и после каждого шага сверить запуск штатного таймера, версии работающих Hub и ShellMCP и безопасное чтение с действующей авторизацией. Если требуется ручной переход или таймер честно отложил установку, указать это явно. Ручная установка не считается автоматической.
- `installer-update-reinstall`: проверить штатные Update и явный Reinstall в официальном curl-bash установщике для существующих Node и Full. Подтвердить версию живого процесса и сохранность конфигурации и данных.
- `installer-fail-before-mutation`: проверить, что конфликт Node/Full отклоняется до загрузки и записи. Отдельная проверка неподдерживаемой команды уже исправлена.
- `queue-poll-401`: выяснить и устранить причину отказа Hub на конкретном узле. Точная диагностика уже исправлена, правила доступа не менялись.
- `updater-github-403`: отделить проверку наличия новой версии от выбора следующего допустимого перехода. После лимита GitHub показывать отсрочку, не читать старые страницы после подтверждённой границы и не перескакивать выпуск.
- `installed-timer-aa-prime`: подтвердить штатное автообновление между соседними версиями на изолированном стенде с установленным таймером. Внешняя приёмка: штатный таймер без ручного запуска установки переводит живой процесс на следующую версию, не перепрыгивая релизы. Временная отсрочка указывает причину и не выглядит как установка; после снятия её причины обновление возобновляется штатно, без отключения защит.

## [1.2.6.0] — не выпущен

- Плановый откат требует точную текущую ревизию. При несовпадении обновлятор останавливается до переключения; обычный режим отката не изменён.
- В локальной проверке кандидата прямые MCP-вызовы с 1.2.5.1 прошли в обе стороны. С адресом владельца из исходного ответа квитанция вернулась с первой попытки, действие выполнилось один раз, чужой доступ отклонён.
- Бесшовный откат не подтверждён: на изолированном стенде после переключения первый ожидавший запрос за квитанцией получил HTTP 502. Полная приёмка и раскатка не проводились.

## [1.2.5.1] — не выпущен

- Обновлятор Windows распознаёт своё задание планировщика, даже если установка записана коротким путём, и по-прежнему не меняет чужие задания.
- HTTP-сбои сохраняются в отдельный журнал без содержимого запросов; успешные запросы не вытесняют эти записи.
- Подготовка выпуска проверяет точный исходный коммит предыдущей опубликованной версии. Быстрый прогон ветки не отменяет её полный прогон.
- Исполнитель больше не удаляет свежие квитанции задач при переполнении квоты хранилища (раньше они стирались за 15 секунд, и чтение результата долгой команды возвращало owner_unavailable); по квоте удаляются только квитанции старше часа.
- Проверенный публичный коммит можно перенести в main без пересоздания SHA. Повторный полный прогон не требуется при совпадении исходников, дерева, CI и артефактов.
- Публикатор принимает полный ручной прогон того же коммита с main или ветки этого выпуска. Сверяются текущий публичный main, источник, попытка прогона, обязательные тесты и пакеты. Быстрый прогон ветки, PR и неподписанные пакеты не заменяют релизные проверки.
- У каждого OAuth-подключения может быть своё имя. Его можно задать при подключении и изменить в WebUI, не меняя права и не выдавая заново токены. Для старого режима, который не создаёт отдельного подключения, поле имени не показывается.

- При смене управляющего узла неподтверждённая новым узлом запись аудита остаётся в очереди; повторная доставка не создаёт дубликат.
- Редактор профилей сохраняет черновик при конфликте и запрашивает актуальную версию перед сохранением. Явно пустые права не превращаются в унаследованные.

- Список машин отдельно показывает имя хоста, сообщённое узлом. Переименование не меняет идентификаторы и права, а одинаковое имя не объединяет разные установки.
- WebUI группирует несколько подтверждённых локальных экземпляров под одной машиной. Права, цели и история остаются за конкретным экземпляром; непроверенные удалённые экземпляры не объединяются.
- В WebUI можно сохранить алиас машины и явно объединить проверенные экземпляры. Группу можно расформировать; одинаковый hostname не объединяет машины, а права и задачи остаются за экземплярами.
- Старому MCP-клиенту больше не возвращается незапрошенная квитанция задачи дочернего MCP. Исход сообщается как неизвестный без повторного запуска или раскрытия чужого идентификатора.

## [1.2.5.0] — не выпущен

- Установка узла по умолчанию выполняет обычные команды от обычного пользователя: при `sudo` — от того, кто запустил установку (SUDO_USER), без root — от самого пользователя, при входе под root — от единственной обычной учётной записи; root остаётся только на машине без обычного пользователя и доступен явно через run_as_user=root или sudo.
- Перед выпуском Node проверяется сквозное обновление с одного предыдущего опубликованного выпуска. Для 1.2.5.0 это 1.2.4.9: CI сам выбирает пакет, сверяет SHA-256 и сохраняет проверку квитанций и запрет повтора команды с неизвестным исходом.
- Автообновление Node на Linux и macOS выбирает следующий опубликованный выпуск, а не последний. Без полного индекса или пакета для нужной архитектуры шаг откладывается вместо пропуска версии.
- Мост обновления не отправляет запрос, если его срок ожидания истёк до подключения к новому процессу.
- Старые клиенты REST по-прежнему получают прежний формат списка машин и новое отображаемое имя после переименования; расширенный поиск MCP сохранён.
- Узел-reader запоминает проверенный у writer токен на 30 секунд: холодный тяжёлый вызов в свежем чате больше не заканчивается ошибкой owner_unavailable.
- Поиск машин в Hub находит их в любом состоянии по имени, метке, псевдониму, хосту, URL и тегам; офлайн-машины видны по умолчанию с пометкой состояния, при неоднозначности перечисляются id кандидатов, а нечёткое совпадение помечается как ближайшее.
- После одобрения исполнителя другим узлом чтение без перезапуска принимает решение и больше не пытается локально переписать реестр.
- В пользовательской установке macOS команда BezHook доступна в новой сессии zsh; существующие настройки PATH сохраняются.

## [1.2.4.9] — не выпущен

- Лендинг became.bezrabotnyi.com снова ведёт приватную аналитику визитов: загрузчик сохраняет только источник визита, кампания передаёт метку, некорректный источник ничего не загружает.
- Проверка BezHook в Linux больше не требует привилегированного порта, а перечень операций учитывает маршрут входа из встроенного компонента.
- Каналы обновлений Node: настройка узла выбирает канал `stable` (как раньше, метки `node-v`) или `fleet` (опубликованный стабильный полный релиз); `gptadmin node update` без `--package` применяет канал узла сразу, с теми же проверками, что и таймер.
- Установщик Windows и его SHA-256 доступны по постоянным адресам сайта без смены GitHub Latest.

- Команда `gptadmin version` показывает установленную версию даже без файла VERSION рядом с CLI.
- Windows: установка обычной командой работает без заданной роли и сохраняет автоматический выбор роли.
- Встроенный BezHook предоставляет `expose_service` в основном списке инструментов Bez Hands. Отзыв и истечение срока ссылки закрывают и открытые соединения. Инструмент можно отключить через `GPTADMIN_BEZHOOK_ENABLED=false`.
- Без аккаунта можно запросить свободное имя командой `bezhook 3000 --sub myapp`. Если имя занято или зарезервировано, команда завершится с ошибкой и не подменит адрес.
- Если шлюз отклонил вход, BezHook сообщает об этом без вывода секретов и завершает команду с ошибкой, когда ни один шлюз не принял подключение.
- Восстановление перед обновлением 1.2.4.7 сверяет весь подписанный состав сети, сохраняя отдельную пару обновляемых серверов и исходную запись о сбое.
- Подготовлена следующая ветка исправлений и улучшений Bez Hands.
- Запланированы новые возможности BezHook и отдельное управление каналами обновлений.

## [1.2.4.8] — не выпущен

- Проверка обновления в CI повторяет поддерживаемый порядок обновления: drains писателя держится до замены старого читателя, три параллельных писателя встречают окно остановки узла, отказ 503 с конвертом JSON-RPC распознаётся как явный отказ и повторяется, неизвестный исход или пустой 502/503 не проходит.

### Уже доступно пользователям
- На сайте Bez Hands доступен публичный установщик `https://became.bezrabotnyi.com/install.sh`, использующий закреплённую версию установочного CLI. Публичная сборка также предоставляет установочные артефакты.

### В кандидате, но ещё не выпущено
- После отказа узла чтения исполнитель заново подключается к очереди, чтобы получить квитанцию уже выполненной команды при восстановлении маршрута.
- После отключения входного узла повтор фоновой команды с тем же ключом на исполнившем её узле возвращает исходную квитанцию без повторного запуска.
- Отказ второго сервера принять незнакомую квитанцию больше не задерживает её доставку на исходный сервер.
- Обновление одной командой: `curl … | bash` на хосте с управляемым Node больше не ставит вторую копию установки, а обновляет в защищённом порядке — писатель ограждается до замены читателя, читатель восстанавливается и переподключается к писателю, затем обновляется писатель. При обновлении обычной установки локальный узел сначала завершает принятые команды и только потом останавливается, приём команд восстанавливается при успехе и при откате. Автообновление Node начиная с 1248 использует тот же защищённый порядок; установленный автообновитель 1247 этой защиты не имеет.
- После отключения входного узла повтор фоновой команды с тем же ключом на исполнившем её узле возвращает исходную квитанцию без повторного запуска.
- Отказ второго сервера принять незнакомую квитанцию больше не задерживает её доставку на исходный сервер.
- В разделе «Задачи» снова можно остановить работающий процесс и увидеть подтверждение исполнителя. После перезапуска сервера и переименования машины доступен исходный защищённый вывод без постоянной копии на сервере.
- Node: исправлено получение номера задачи и её отмена до подтверждения на удалённом узле. Сервер направляет запрос узлу, который принял задачу.
- Node: исправлены загрузка файлов и копирование между узлами, уведомления о задачах в общем потоке с ресурсами и передача ожидающей локальной команды исполнителю перед плановым перезапуском.
- История ShellMCP: после перезапуска или смены Сервера список задач и результаты запрашиваются у исполнителя. При недоступности исполнителя список отмечается как неполный.
- Архитектура: принято целевое хранение ключей и результатов операций у исполняющего Клиента с получением по запросу через Сервер; реализация и миграция ещё не заявлены выполненными.
- Разработка: тесты приводятся к действующим принятым архитектурным решениям без ослабления сохраняемых пользовательских гарантий.
- Для восстановления квитанции после обрыва обновите и Hub, и исполнителя до 1.2.4.8 до первой записи. Исполнитель 1.2.4.7 принимает запись от нового Hub, но при повторе через другое задание может не вернуть результат. Обновление не восстанавливает старые квитанции задним числом.
- Для неповторяемой записи через `/mcp` на Shell задайте уникальный ключ с первого вызова. Если ключ не указан, сервер создаст его сам. После обрыва повторяйте ту же команду с тем же ключом и подключением на том же исполнителе. Обновление токена OAuth сохраняет подключение, новое подключение может выполнить команду повторно. Исполнитель распознаёт повтор в течение окна хранения (по умолчанию 15 минут). Если закодированная квитанция превышает 16 КиБ, при повторе можно получить подтверждение выполнения без вывода. Не запускайте команду с новым ключом ради вывода.
- Кворум сохраняет историю заданий и квитанции, но не передаёт между серверами входные данные очередей Shell и Relay. После смены лидера накопленные команды не запускаются автоматически.
- Windows: установщик ставит встроенный BezHook и выдаёт персональный адрес Reader — идентичность готовится при установке, проверяется у издателя по HTTPS и активируется только после проверки (в том числе при запуске от SYSTEM); существующая установка с Reader защищена при обновлении.
- Проверка обновления: изолированный вход выявляет сбои чтения и записи в тесте непрерывности.
- Установщик (Linux, режим пользователя): службы остаются работать после закрытия сессии ssh или терминала — установщик включает linger для пользователя, а если прав не хватило, печатает одну команду для этого.
- Установщик: обновление установки с ролью узла ставит бинарник узла (gptadmin-node), а не Hub — обновление больше не откатывается с ошибкой `local Hub health check failed after update`.
- Установщик: когда установка с ролью узла обновляется вместе со службой исполнителя, исполнитель больше не переключается на локальный Hub — он продолжает ходить в свой Hub вместо вечных отказов 401.
- OAuth: экран согласия показывает роль владельца; при повторном подключении выбор прав приложения и делегирования остаётся раздельным.
- Установщик: обновлены подписи графического мастера macOS и Windows; улучшены выбор пакета обновления, проверка архивов и сохранение рабочего маршрута при установке.
- Запрос секрета `secret_request` уже присутствовал в 1.2.4.7 и остаётся в каталоге и реализации сервера в кандидате. В подсказке кандидата уточнено, что он предназначен только для разрешённых встроенных секретов; при разрешённом доступе он использует сохранённый секрет или предлагает защищённую форму. Это не подтверждает доступность инструмента для каждого подключения.
- Hub: опрос очереди на читателе больше не отвечает ошибкой 503, когда писатель недоступен, не отвечает или отказал — отдаётся локальная очередь.
- Hub: после контролируемого перезапуска писателя упорядоченный вход восстанавливается за секунды; перезапущенный Hub не отвечает «готов к записи» с устаревшим зеркалом, каждый отказ входа называет свою причину.
- Автообновление: допуск по кворуму принимает подписанный список узлов с дополнительными участниками без права голоса (например, публичный Full-установщик). Ранее каждый голосующий узел отказывал, и автообновление не запускалось.
- Установщик: без управляющего терминала (docker, cloud-init, ssh без -t) установка не падает на `/dev/tty`, а продолжает тихую настройку.
- Непрерывное обновление: отказ записи в окно останова писателя возвращает структурированный ответ «не выполнено», и клиент повторяет ту же запись.
- Hub: писатель упорядоченного набора допускается, если его называет любой участник подписанного ростера; ответ о допуске больше не зависит от порядка ответов членов.
- Expose Service: исходящий поток expose доставляется на свой узел назначения; раньше запрос уходил в файловый поток и цель на другом узле отвечала 502.

### Проверено
- На Ubuntu публичная команда установки проверена для версии 1.2.4.7.
- Выбор роли владельца и повторное подключение OAuth прошли проверку в изолированной Ubuntu VM на упакованном кандидате с исправлением экрана согласия; это не подтверждает весь окончательный выпуск.

### Ожидает проверки
- Финальный кандидат и обновление существующей установки 1.2.4.7, включая непрерывность работы, сохранение данных и откат; покрытие OAuth с пустым профилем в выпускном тесте.
- Реальная установка через командную строку macOS после изменения мастера; доступность `secret_request` и причины отказов для затронутых подключений расследуются.

### Не включено или отложено
- [ADR 0004](docs/adr/0004-bezhook-one-publisher.md) описывает единый способ публикации ссылок через BezHook для командной строки и `expose_service`. Сам переход не входит в этот выпуск.
- Дополнительные исправления восстановления и обновление устаревшего резервного узла не реализованы.
- Публичный Product CI завершился ошибкой: при проверке непрерывного обновления не была получена квитанция дочернего вызова. Причина и исправление пока не подтверждены.

### Обновление с 1.2.4.7
- По правилам продукта поддерживается обновление одной командой; существующим установкам не требуется новая установка по замыслу. Однако реальный переход на окончательный кандидат, сохранение настроек и возможность отката ещё должны пройти выпускную проверку.
- Само обновление с 1.2.4.7 до 1.2.4.8 не меняет, каким подключениям доступны `secret_request` и другие инструменты: это определяется профилем доступа и согласием для каждого подключения. В обеих версиях полный доступ владельца включает их в список, а ограниченные профили и клиенты с ограниченным делегированным доступом — нет. Если подключение потеряло инструменты, владелец должен подключить его заново с нужными правами.
- В изолированной проверке поведение обеих версий совпало; список инструментов полного доступа владельца сохранился после перезапуска, повторного подключения с сохранением прав и одного перехода с 1.2.4.7 на 1.2.4.8.

## [Unreleased]

### Preferred providers — contract v1 (after build 1247)
- Client and Server + Client user setup now offer independent browser, desktop
  and credential preferences. Existing installations keep their choices. The
  Hub projects caller-visible readiness through `discover({query:"slots"})`.
  See [provider choices and prerequisites](docs/components/PREFERRED_SLOTS.md).

### Added
- `scripts/grepmesh_api_mcp.py`: call a GrepMesh MCP endpoint directly (`search`,
  `search_text`, `search_status`, `find_paths`, `read_text`) over the 2026-07-28 or the
  legacy initialize handshake; the endpoint and token come from `GREPMESH_MCP_URL` and
  `GREPMESH_MCP_TOKEN`.
- Optional active MCP schema resources: a compact index, per-server full definitions
  and an explicitly selected full snapshot, with stable identities, current ACLs,
  bounded discovery/cache and explicit partial, stale or unavailable status.
- file_transfer versioned contract 2: stateless stat (with opt-in hash=true SHA-256) and list (sorted, bounded to 1000 entries, optional pattern glob) metadata reads inside the same ACL roots, and upload_replace which atomically replaces an existing file at commit only while its digest still equals expected_sha256 (compare-and-swap without a sidecar file plus mv). The Hub advertises the extended schema only for executors reporting file_transfer_version 2 and rejects the new actions early on older nodes; read-only profiles may use stat and list.
- shell_exec results now include stdout_base64 whenever the captured stdout tail contains terminal control characters or invalid UTF-8: the JSON string form survives transport byte-exact but terminals visually swallow CSI-style sequences and JSON encoding replaces invalid UTF-8 bytes, so the base64 copy keeps the original bytes verifiable.
- Public facade search, schema and discover responses now carry target_title next to opaque short target ids, so external bootstrap clients can pick a host without probe calls.

### Changed
- The rights screen offers the rights tree the owner agreed on (2026-12-12): other connections; one rule for every machine (commands, files, all files or folders); "new machines" on demand; a folded list of machines, each with "configure this machine separately"; and where to save it — a new profile or a change of an existing one (for every connection that uses it). The access profile model enforces it per machine: folders limit only the machines they are named for (the other machines keep their commands and all files), and `denied_tools` removes a tool from one machine when the rule for new machines grants it everywhere.

### Fixed
- The Node updater ends calmly when the installed Node is newer than the public release or runs a local build of the current release version (it used to fail the timer unit every run).
- Ordered members reject self/reader WebSocket ownership and reconnect after coordinator loss; stale bearer proofs refresh the pinned authenticated snapshot once before dispatch. Admin instructions, journal source, root capability and audit coverage now match the installed Node.
- The rights screen of an existing connection offers the signed-in owner every usable profile (first entry: full owner access — the owner role, no profile, every machine), a plain-language description of the chosen profile (machines, commands, files, other connections) and the manual rights block, even for a connection with an assigned profile. The fleet acknowledgement is asked only for a fleet-wide choice. All consent texts are in Russian.
- The OAuth consent is one order on every connect and reconnect: the owner password screen first, then the rights screen (the current rights, keep them / pick an approved profile / set them by hand), then the redirect with the code. The separate review page and its second password prompt are gone; a refused confirmation is shown on the rights screen in Russian and is audited.
- A confirmed reconnect replaces every active refresh grant of the connection. A connector that held two grants under one registered callback (the ChatGPT connection, 2026-12-11) could never reconnect: the owner confirmed the page and the token exchange was still refused.
- A node drain no longer waits forever on a receipt the Hub will never accept. A receipt
  refused with a final answer (400, 404 or 409) five times in a row moves byte for byte to
  the dead-letter directory beside the outbox (`<outbox>.dead`, with an `.undeliverable`
  record naming the Hub's status) and is not retried again; returning its `.json` file to
  the outbox under the receipt's own name, `<job id>.json`, resumes delivery (a later copy
  is kept aside under a name with a timestamp and has to be renamed first). A refused
  credential (401, 403) or an unavailable Hub keeps its retry, and such a receipt stops
  holding the drain after five failed deliveries or 150 s since it was stored, while it
  stays in the outbox with its schedule. A file in the outbox that is not one of this
  executor's receipts never holds a drain, and a receipt that could not be read at one
  look is looked at again instead of being taken for such a file.
- Child MCP results relayed to a Hub client carry `resultType: "complete"` when the child
  server omits it, for direct child results and for results returned through the relay;
  modern clients require it on every successful `tools/call`.
- A remote child MCP server pinned to protocol 2026-07-28 is called statelessly: every
  request carries the protocol version, client capabilities and client info in `_meta`
  together with `MCP-Protocol-Version`, `Mcp-Method` and `Mcp-Name` headers instead of a
  session `initialize`.
- Ordered mesh: the daemon socket file left behind by a forcibly stopped observer is
  removed before the daemon is restarted. The daemon refuses an existing path, so such
  a node came back without an observer, still reported one, and followed an empty view
  once the status file had aged out.
- Ordered mesh readers no longer run the membership writer tick (writer lease renewal
  and member lease expiry) when there is no quorum node.
- A configured ordered file without peers starts standalone exactly like a missing one
  instead of refusing to start.
- Saving content identical to an existing durable source returns the existing handle
  without allocating new database pages.
- The reader repair route follows the address behind its HTTPS origin only while
  `/healthz` names itself the writer; a healthy reader or an unreachable origin keeps the
  recorded route.
- The OpenWrt ingress operator check accepts the ordered-mesh health body with the
  trailing newline the Hub writes.
- Ordered mesh keeps one observer per node: with a mesh socket the Hub supervises only `meshd`
  and republishes its view into the status file, so the daemon and the file can no longer
  disagree about the coordinator. A status file that no observer refreshes no longer fences
  writes, an unreachable daemon falls back to the last fresh view, and `/healthz` reports
  mesh NodeIds with `ordered` diagnostics (`observer`, `coordinator`, `roster_member`,
  `status_fresh`, `writable`).
- Ordered mesh: an access profile replicated without its instruction set no longer stops the
  node at boot. The profile keeps its restrictions, requests bound to it fail closed on the
  instruction context, and `/healthz` lists it under `access_profiles_dangling`.
- Secret redaction also covers stdout_base64 before shell results are returned or persisted.
- Server inventory resources and direct resource routes enforce current target and
  personal-connection access instead of exposing the global inventory.
- Child schema discovery follows bounded `tools/list` pagination and only declares
  completeness after successful enumeration; malformed definitions cannot disappear
  through access filtering while retaining a complete marker.
- Schema cache failures do not extend stale retention beyond the last successful
  read, and registry changes during a snapshot prevent a false complete result.

### Changed
- The Node lifecycle manager can enroll an external member through a private identity file and stdin-only join grant, with an explicit advertised endpoint and connect IP.

### Performance
- Reuse delivered profile-instruction receipts for the same authenticated credential and profile by default, avoiding repeated receipt transmission on each Hub call.

### Fixed
- Failover promotion tolerates a briefly incomplete procfs argument read for its own unreaped FRP child, then still requires exact executable, configuration and process ownership.
- FRP ownership failures now identify failed checks without disclosing process arguments; strict ownership enforcement is unchanged.
- A drained Node package update can set an explicit HTTPS legacy-origin allowlist with automatic environment rollback on failure.
- The HAOS app now passes an explicit legacy-origin allowlist into bearer issuer and resource validation for credentials issued before a public-origin migration.
- Node drain closes executor poll admission and counts accepted polls until callbacks are reserved, avoiding a false idle report during task delivery.
- Quorum leaders preserve encrypted undispatched executor input across leader changes and avoid replaying started work; enrolled follower requests use the leader queue.
- Quorum task log replay validates an atomic cumulative checkpoint before accepting historical entries; old quorum snapshots without this checkpoint require an explicit migration. Follower drain remains unavailable until leader-owned in-flight work can be verified.
- The browser OAuth callback now delivers its PKCE-bound authorization code to
  the chat-site opener; the bridge still validates the Hub origin and OAuth state.
- An asynchronous webhook dispatcher no longer starts a job after it has already
  reached a terminal state, so late progress updates remain rejected.
- Nodes in the `failed` state were invisible: the status filter offered no way to select
  them, the Overview attention panel truncated its list to six rows, and the summary tile
  counted only online and stale, so the numbers contradicted both each other and the node
  total. Failed nodes are now filterable, listed first, counted, and labelled in Russian.
- Child nodes inherited their parent host label, so a shell target, a file target and a
  child MCP on the same machine rendered as identical rows. Rows now carry a kind
  qualifier such as «MCP-компонент: BrowserOS» next to the friendly name.
- For online nodes `last_seen` is the hub poll time, which tracked the current clock and
  answered nothing. Recent values now render as «только что» / «N минут назад», with the
  exact timestamp in the tooltip; stale and failed nodes keep absolute time.

### Changed
- An issued token now states its granted scopes, access mode and expected expiry, in the
  result block and on the client card. The result block sits next to the issuing form
  instead of at the top of the page, the form has an «Отмена» action, and the result
  includes the Hub endpoint plus a copy-ready `mcp.json` server entry.

### Fixed
- Admin UI renders timestamps as readable local date and time instead of raw
  Unix seconds on the Servers, Overview and Jobs screens, for ISO strings,
  Unix seconds, Unix milliseconds and missing values.

### Changed
- The managed-token form on the Clients screen is now reachable from a primary
  "Новый клиент" entry point, stays visible while the client list is loading or
  failed to load, and shows the granted scopes plus a copy-ready
  `Authorization: Bearer ...` header for `mcp.json`.


## [1024] - 2026-10-17

### Added
- Code Mode chains authorized MCP tools in a bounded JavaScript runtime and returns only selected JSON.
- Profile-specific instruction delivery before execution, with versioned context receipts and refresh after rule changes.
- Portable GPTAdmin plugin 1.3.0 packaging alongside the existing Codex format.

### Fixed
- Secret request and status tools are routed through the generic Hub execution facade.
- Installation, update verification and acceptance clients obtain the current instruction context before dispatch instead of failing on the new precondition.
- Exact tool-schema selection stays scoped even with full detail; compact successful replies retain expandable diagnostics.
- Regression coverage for profile isolation, current-context admission, reader restrictions and cross-node delivery.

## [139] - 2026-08-02

### Fixed
- Private-source releases no longer fail solely because GitHub does not offer
  artifact attestations to user-owned private repositories; manifest, SBOM,
  installer verification and vulnerability gates remain mandatory.

## [138] - 2026-08-02

### Fixed
- Release documentation no longer links to host-local incident attachments or
  disposable logs that are absent from a clean source checkout.

## [137] - 2026-08-02

### Added
- Durable OAuth refresh-token support for MCP/ChatGPT connections, including
  `offline_access` discovery metadata and digest-only rotating credentials.
- Explicit documentation for the one-time reconnect required by sessions that
  predate refresh support.

### Changed
- HAOS GPTAdmin Hub Standby now deploys as app version 1.0.6 and fails closed
  when Supervisor rejects an update or the requested listener build is absent.
- Release identity advances to build 137 so the private source tag and public
  release do not regress behind existing v136 artifacts.

### Added
- AGPL-3.0 license
- SECURITY.md (responsible disclosure policy)
- CONTRIBUTING.md (dev setup, code style, PR process)
- CODE_OF_CONDUCT.md (Contributor Covenant v2.1)
- Open-core launch plan (`docs/OPEN_CORE_PLAN.md`)
- New README with vision, architecture diagram, quickstart, 3 adapters, use-cases
- pyproject.toml: license metadata, classifiers, keywords

### Changed
- `.gitignore`: fixed broken merge conflict markers, merged duplicates, added
  `.claude/`, `.serena/`, `*.tar.gz`, `*.zip`, `ngrok_url.txt`, `.cloudflared/`,
  `scripts/check_mac_tunnel_matrix.env`

### Removed
- `gptadmin_refactor_2026-05-11_15-18-03.tar.gz` (repo junk)
- `root_hub_license_refactor.zip` (repo junk)
- `.claude/`, `.serena/` (private AI-assistant settings)

### Security
- Scrubbed leaked `MCP_AUTH_TOKEN` from git history via `git filter-repo`
- Scrubbed leaked `CTL_TOKEN` / `ADMIN_PASSWORD` from git history

## [0.1.0] - 2025-05-01

### Added
- Initial release of GPT‑Админ
- `gptadmin_hub` — MCP hub, proxies commands to agents
- `shellmcp` — shell agent (Python + Go) for target machines
- Three adapters: OpenAI Action, MCP remote SSE, browser extension (userscript)
- CLI (`gptadmin`): setup, tunnel (FRP/Cloudflare), status, logs
- Web panel at `/admin` (queue, agent/MCP health, logs)
- OAuth for OpenAI SDK
- Auto-tunnel via FRP and Cloudflare
- Install scripts for Linux/macOS/Windows (user-mode and system-mode)
